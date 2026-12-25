// Go Notebook web server.
//
// Run from the project folder:   go run ./web
// Then open                      http://localhost:8080
//
// How it works (using the project's own programs):
//  1. Every notebook cell is written to web/work/cell_N.go.
//  2. main.go (the generator) is built and run on those files -> func_map.go.
//  3. run.go + func_map.go + the cells are built into one program and started.
//  4. Calling a function = typing its name at run.go's "Func -> " prompt.
//     The process stays alive, so variables keep their values between calls,
//     until a cell's code changes and everything is rebuilt.
package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

//go:embed index.html
var indexHTML []byte

const prompt = "Func -> " // printed by run.go before it reads a name

type Cell struct {
	ID   string `json:"id"`
	Code string `json:"code"`
	Join bool   `json:"join"` // put in the same file as the cell above
}

type Notebook struct {
	mu       sync.Mutex
	root     string // folder with main.go and run.go
	work     string // web/work
	cells    []Cell
	builtSig string
	funcs    map[string][]string // cell id -> callable functions
	runs     map[string]string   // cell id -> hidden function holding the cell's statements

	proc   *exec.Cmd
	stdin  io.WriteCloser
	out    chan string
	stderr *bytes.Buffer
}

func exe(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

var (
	// "func name() {" or "func (a *App) Name() {"  -> groups: receiver type, name
	funcDecl  = regexp.MustCompile(`(?m)^func\s+(?:\(\s*(?:\w+\s+)?\*?(\w+)\s*\)\s*)?(\w+)\s*\(\s*\)\s*\{`)
	mapKey    = regexp.MustCompile(`"([^"]+)":`)
	cellFile  = regexp.MustCompile(`(?:\.[\\/])?cell_(\d+)\.go`)
	cmdHeader = regexp.MustCompile(`(?m)^# command-line-arguments\r?\n`)
	runFrame  = regexp.MustCompile(`main\.__run_(\d+)\(\)`)
	realPos   = regexp.MustCompile(`\[[^\]\n]*\.go:\d+(?::\d+)?\]`)
)

// ---------- notebook storage ----------

func (nb *Notebook) file() string { return filepath.Join(nb.work, "notebook.json") }

func (nb *Notebook) load() {
	if data, err := os.ReadFile(nb.file()); err == nil && json.Unmarshal(data, &nb.cells) == nil && len(nb.cells) > 0 {
		return
	}
	// First start: open test.go as the first cell.
	code := "import \"fmt\"\n\nfunc hello() {\n\tfmt.Println(\"Hello from Go!\")\n}\n"
	if data, err := os.ReadFile(filepath.Join(nb.root, "test.go")); err == nil {
		code = string(data)
	}
	nb.cells = []Cell{{ID: "c1", Code: code}}
}

func (nb *Notebook) save() {
	data, _ := json.MarshalIndent(nb.cells, "", "  ")
	os.WriteFile(nb.file(), data, 0644)
}

// rawFuncs lists functions straight from the code (before building).
func (nb *Notebook) rawFuncs() map[string][]string {
	m := map[string][]string{}
	for _, c := range nb.cells {
		m[c.ID] = []string{}
		for _, f := range funcDecl.FindAllStringSubmatch(c.Code, -1) {
			if f[1] != "" {
				m[c.ID] = append(m[c.ID], f[1]+"."+f[2]) // method: App.Try
			} else if f[2] != "main" && f[2] != "init" {
				m[c.ID] = append(m[c.ID], f[2])
			}
		}
	}
	return m
}

func signature(cells []Cell) string {
	var b strings.Builder
	for _, c := range cells {
		b.WriteString(c.Code)
		fmt.Fprintf(&b, "\x00%v\x00", c.Join)
	}
	return b.String()
}

// splitImports removes the package line and import declarations from a cell
// (leaving blank lines, so line numbers stay the same) and returns the imports,
// so cells joined into one file can have all their imports moved to the top.
func splitImports(code string) (string, []string) {
	lines := strings.Split(strings.ReplaceAll(code, "\r\n", "\n"), "\n")
	var imports []string
	inBlock := false
	for i, line := range lines {
		t := strings.TrimSpace(line)
		switch {
		case inBlock:
			if t == ")" {
				inBlock = false
			} else if t != "" && !strings.HasPrefix(t, "//") {
				imports = append(imports, t)
			}
		case strings.HasPrefix(t, "package "):
		case t == "import (" || t == "import(":
			inBlock = true
		case strings.HasPrefix(t, "import "):
			imports = append(imports, strings.TrimSpace(t[len("import "):]))
		default:
			continue
		}
		lines[i] = ""
	}
	return strings.Join(lines, "\n"), imports
}

// ---------- build + process ----------

func goCmd(dir string, args ...string) (string, error) {
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (nb *Notebook) ensureBuilt() (rebuilt bool, errText string) {
	if nb.proc != nil && signature(nb.cells) == nb.builtSig {
		return false, ""
	}
	nb.stop()
	if errText = nb.build(); errText != "" {
		return true, errText
	}
	nb.builtSig = signature(nb.cells)
	return true, ""
}

func (nb *Notebook) build() string {
	os.MkdirAll(nb.work, 0755)
	old, _ := filepath.Glob(filepath.Join(nb.work, "cell_*.go"))
	for _, f := range old {
		os.Remove(f)
	}

	// Group cells: a cell with Join goes into the same file as the cell above.
	var groups [][]int
	for i, c := range nb.cells {
		if i > 0 && c.Join {
			groups[len(groups)-1] = append(groups[len(groups)-1], i)
		} else {
			groups = append(groups, []int{i})
		}
	}

	files := []string{}
	runs := map[int]string{}
	for _, g := range groups {
		name := fmt.Sprintf("cell_%d.go", g[0]+1)
		os.WriteFile(filepath.Join(nb.work, name), []byte(buildGroup(nb.cells, g, runs)), 0644)
		files = append(files, name)
	}
	nb.runs = map[string]string{}
	for idx, fn := range runs {
		nb.runs[nb.cells[idx].ID] = fn
	}

	// The runner: run.go, copied as is.
	src, err := os.ReadFile(filepath.Join(nb.root, "run.go"))
	if err != nil {
		return "cannot read run.go: " + err.Error()
	}
	os.WriteFile(filepath.Join(nb.work, "run.go"), src, 0644)

	// The generator: main.go -> gen, run on the cell files -> func_map.go.
	gen := filepath.Join(nb.work, exe("gen"))
	if out, err := goCmd(nb.root, "build", "-o", gen, "main.go"); err != nil {
		return "building the generator (main.go) failed:\n" + out
	}
	genCmd := exec.Command(gen, files...)
	genCmd.Dir = nb.work
	if out, err := genCmd.CombinedOutput(); err != nil {
		return "generator failed:\n" + string(out)
	}

	runner := filepath.Join(nb.work, exe("runner"))
	args := append([]string{"build", "-o", runner, "run.go", "func_map.go"}, files...)
	if out, err := goCmd(nb.work, args...); err != nil {
		out = cmdHeader.ReplaceAllString(out, "")
		out = realPos.ReplaceAllString(out, "") // drop "[C:\...\cell_1.go:5:6]"
		return cellFile.ReplaceAllString(out, "Cell $1")
	}

	// Which functions made it into FuncMap?
	inMap := map[string]bool{}
	if data, err := os.ReadFile(filepath.Join(nb.work, "func_map.go")); err == nil {
		for _, k := range mapKey.FindAllStringSubmatch(string(data), -1) {
			inMap[k[1]] = true
		}
	}
	nb.funcs = map[string][]string{}
	for id, names := range nb.rawFuncs() {
		nb.funcs[id] = []string{}
		for _, n := range names {
			if inMap[n] {
				nb.funcs[id] = append(nb.funcs[id], n)
			}
		}
	}

	return nb.start(runner)
}

func (nb *Notebook) start(runner string) string {
	cmd := exec.Command(runner)
	cmd.Dir = nb.work
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	stderr := &bytes.Buffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return "cannot start program: " + err.Error()
	}
	ch := make(chan string, 64)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := stdout.Read(buf)
			if n > 0 {
				ch <- string(buf[:n])
			}
			if err != nil {
				close(ch)
				return
			}
		}
	}()
	nb.proc, nb.stdin, nb.out, nb.stderr = cmd, stdin, ch, stderr

	if text, status := nb.readUntilPrompt(10 * time.Second); status != "ok" {
		msg := nb.collectExit(status)
		return "program did not start (" + status + "):\n" + text + msg
	}
	return ""
}

// readUntilPrompt returns what the program printed before its next "Func -> ".
func (nb *Notebook) readUntilPrompt(timeout time.Duration) (string, string) {
	acc := ""
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		if i := strings.Index(acc, prompt); i >= 0 {
			return acc[:i], "ok"
		}
		select {
		case s, open := <-nb.out:
			if !open {
				return acc, "exited"
			}
			acc += s
		case <-timer.C:
			return acc, "timeout"
		}
	}
}

// collectExit stops/reaps the process and returns its stderr (panics etc).
func (nb *Notebook) collectExit(status string) string {
	if nb.proc == nil {
		return ""
	}
	if status == "timeout" {
		nb.proc.Process.Kill()
	}
	for range nb.out {
	}
	nb.proc.Wait()
	msg := nb.stderr.String()
	nb.proc, nb.builtSig = nil, ""
	return msg
}

func (nb *Notebook) stop() {
	if nb.proc == nil {
		return
	}
	nb.stdin.Close()
	nb.proc.Process.Kill()
	nb.collectExit("stopped")
}

func (nb *Notebook) call(name string) (output, note string) {
	fmt.Fprintln(nb.stdin, name)
	text, status := nb.readUntilPrompt(15 * time.Second)
	switch status {
	case "exited":
		text = runFrame.ReplaceAllString(text+nb.collectExit(status), "main.(cell $1)")
		return cellFile.ReplaceAllString(text, "Cell $1"), "program stopped (panic or os.Exit), so variables were reset"
	case "timeout":
		nb.collectExit(status)
		return text, "stopped after 15 seconds, so variables were reset"
	}
	return text, ""
}

// ---------- HTTP ----------

type runReq struct {
	Cells []Cell `json:"cells"`
	Cell  string `json:"cell"`
	Fn    string `json:"fn"`
}

type runResp struct {
	Output  string              `json:"output"`
	Error   string              `json:"error,omitempty"`
	Note    string              `json:"note,omitempty"`
	Called  string              `json:"called,omitempty"`
	Rebuilt bool                `json:"rebuilt"`
	Funcs   map[string][]string `json:"funcs"`
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func main() {
	root := flag.String("root", ".", "project folder (with main.go and run.go)")
	addr := flag.String("addr", "localhost:8080", "address to listen on")
	flag.Parse()

	abs, _ := filepath.Abs(*root)
	for _, f := range []string{"main.go", "run.go"} {
		if _, err := os.Stat(filepath.Join(abs, f)); err != nil {
			log.Fatalf("%s not found in %s, so run this from the project folder: go run ./web", f, abs)
		}
	}
	nb := &Notebook{root: abs, work: filepath.Join(abs, "web", "work")}
	os.MkdirAll(nb.work, 0755)
	nb.load()

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	})

	http.HandleFunc("/api/notebook", func(w http.ResponseWriter, r *http.Request) {
		nb.mu.Lock()
		defer nb.mu.Unlock()
		writeJSON(w, map[string]any{"cells": nb.cells, "funcs": nb.rawFuncs()})
	})

	http.HandleFunc("/api/save", func(w http.ResponseWriter, r *http.Request) {
		var req runReq
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad json", 400)
			return
		}
		nb.mu.Lock()
		defer nb.mu.Unlock()
		nb.cells = req.Cells
		nb.save()
		writeJSON(w, map[string]any{"funcs": nb.rawFuncs()})
	})

	http.HandleFunc("/api/run", func(w http.ResponseWriter, r *http.Request) {
		var req runReq
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad json", 400)
			return
		}
		nb.mu.Lock()
		defer nb.mu.Unlock()
		nb.cells = req.Cells
		nb.save()

		resp := runResp{}
		rebuilt, errText := nb.ensureBuilt()
		resp.Rebuilt = rebuilt
		if errText != "" {
			resp.Error = errText
			resp.Funcs = nb.rawFuncs()
			writeJSON(w, resp)
			return
		}
		resp.Funcs = nb.funcs

		// A function button calls just that one. Run runs the cell's plain code
		// if it has any; otherwise it calls every function in the cell, in order.
		toCall := nb.funcs[req.Cell]
		if run := nb.runs[req.Cell]; run != "" {
			toCall = []string{run}
		}
		if req.Fn != "" {
			toCall = []string{req.Fn}
		}
		if len(toCall) == 0 {
			resp.Note = "✓ defined"
			writeJSON(w, resp)
			return
		}
		var called []string
		for _, fn := range toCall {
			if !strings.HasPrefix(fn, "__run_") {
				called = append(called, fn+"()")
			}
			out, note := nb.call(fn)
			resp.Output += out
			if note != "" { // panic or timeout: stop here
				resp.Note = note
				if !strings.HasPrefix(fn, "__run_") {
					resp.Note = fn + "(): " + note
				}
				break
			}
		}
		resp.Called = strings.Join(called, ", ")
		writeJSON(w, resp)
	})

	http.HandleFunc("/api/restart", func(w http.ResponseWriter, r *http.Request) {
		nb.mu.Lock()
		defer nb.mu.Unlock()
		nb.stop()
		writeJSON(w, map[string]any{"ok": true})
	})

	fmt.Printf("Go Notebook running at http://%s\n", *addr)
	log.Fatal(http.ListenAndServe(*addr, nil))
}
