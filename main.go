package main

import (
	"bufio"
	"fmt"
	"os"

	"path/filepath"
	"strings"
)

// Usage: gen file1.go [file2.go ...]
// Scans every file for functions and writes func_map.go in the current folder.
func main() {
	if len(os.Args) < 2 {
		fmt.Println("usage: gen file.go [more.go ...]")
		os.Exit(1)
	}
	path, _ := os.Getwd()
	var functions []string
	seen := map[string]bool{}
	for _, name_file := range os.Args[1:] {
		file, err := os.Open(filepath.Join(path, name_file))
		if err != nil {
			panic(err)
		}
		for _, name := range ReadFuncs(file) {
			if !seen[name] { // a duplicate name would break the map literal
				seen[name] = true
				functions = append(functions, name)
			}
		}
		file.Close()
	}
	WriteFuncMap(functions)
}

// ReadFuncs returns the names of functions that FuncMap can hold, with no
// parameters and no return value:
//
//	func name() {          -> "name"
//	func (a *App) Name() { -> "App.Name"  (method, called on a shared AppInstance)
func ReadFuncs(file *os.File) []string {
	var functions []string = []string{}
	buff := bufio.NewScanner(file)
	for buff.Scan() {
		line := buff.Text()
		if !strings.HasPrefix(line, "func ") {
			continue
		}
		receiverType := ""
		if strings.HasPrefix(line, "func (") { // method: "func (a *App) Name() {"
			closeIdx := strings.Index(line, ")")
			if closeIdx < 0 {
				continue
			}
			recv := strings.Fields(line[6:closeIdx]) // ["a", "*App"] or ["*App"]
			if len(recv) == 0 {
				continue
			}
			receiverType = strings.TrimPrefix(recv[len(recv)-1], "*")
			if strings.Contains(receiverType, "[") { // generic type: skip
				continue
			}
			line = "func " + strings.TrimSpace(line[closeIdx+1:])
		}
		end := strings.Index(line, "(")
		if end <= 5 {
			continue
		}
		name := strings.TrimSpace(line[5:end])
		if name == "main" || name == "init" || strings.ContainsAny(name, "[ ") {
			continue
		}
		rest := strings.TrimSpace(line[end:])
		if !strings.HasPrefix(rest, "()") || !strings.HasPrefix(strings.TrimSpace(rest[2:]), "{") {
			continue // has parameters or a return value
		}
		if receiverType != "" {
			name = receiverType + "." + name
		}
		functions = append(functions, name)
	}
	if buff.Err() != nil {
		panic(buff.Err())
	}
	return functions
}

func WriteFuncMap(functions []string) {
	map_iner_text := ""
	instances := ""
	made := map[string]bool{}
	for _, name := range functions {
		if typ, method, ok := strings.Cut(name, "."); ok {
			// one shared value per type, so fields keep their values between calls
			if !made[typ] {
				made[typ] = true
				instances += fmt.Sprintf("var %vInstance = new(%v)\n", typ, typ)
			}
			map_iner_text += fmt.Sprintf(`"%v": func() { %vInstance.%v() },`, name, typ, method)
			continue
		}
		map_iner_text += fmt.Sprintf(`"%v": %v,`, name, name)
	}

	final := "package main\n //Do not toutch \n" + instances + "var FuncMap map[string]func() = map[string]func(){\n" + map_iner_text + "}\n"
	os.WriteFile("func_map.go", []byte(final), 0644)
}
