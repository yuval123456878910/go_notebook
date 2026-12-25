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
	skipped  map[string]string   // cell id -> error, for cells left out of the current build
	useGoRun bool                // Windows blocked runner.exe: start the program with "go run"

	version   int                    // bumps on every edit
	outputs   map[string]*CellOutput // cell id -> last output, shown to everyone
	execCount int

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
	validPkg  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._~/-]*(@[A-Za-z0-9._+-]+)?$`)
	errCell   = regexp.MustCompile(`(?m)^Cell (\d+):\d+(?::\d+)?: (.*)$`) // an error's own line (not "\tCell 1:3: other declaration")
	goRunExit = regexp.MustCompile(`(?m)^exit status \d+\r?\n?`)
	missing   = regexp.MustCompile(`no required module provides package ([^\s;]+)`)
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

// ensureBuilt makes sure a program containing the target cell is running.
// If other cells have compile errors, they are left out (skipped) so the
// target can still run; skipped maps "Cell N" -> its first error.
func (nb *Notebook) ensureBuilt(target string) (rebuilt bool, errText string, skipped []string) {
	if nb.proc != nil && signature(nb.cells) == nb.builtSig && nb.skipped[target] == "" {
		return false, "", nb.skippedNotes()
	}
	nb.stop()
	nb.skipped = map[string]string{}

	tIdx := -1
	for i, c := range nb.cells {
		if c.ID == target {
			tIdx = i
		}
	}
	skip := map[int]bool{}
	for {
		errText = nb.build(skip)
		if errText == "" {
			nb.builtSig = signature(nb.cells)
			return true, "", nb.skippedNotes()
		}
		// Which cells have errors? Leave them out and try again,
		// unless it's the cell being run (then that error is the answer).
		bad := map[int]string{}
		for _, m := range errCell.FindAllStringSubmatch(errText, -1) {
			var n int
			fmt.Sscan(m[1], &n)
			if _, seen := bad[n-1]; !seen {
				bad[n-1] = strings.TrimSpace(m[2])
			}
		}
		_, targetBad := bad[tIdx]
		newBad := false
		for i := range bad {
			if !skip[i] && i >= 0 && i < len(nb.cells) {
				newBad = true
			}
		}
		if targetBad || !newBad || tIdx < 0 {
			if targetBad && len(skip) > 0 {
				errText += "\nThis cell may use something from a cell that has its own error:\n"
				for _, note := range nb.skippedNotes() {
					errText += "  " + strings.TrimPrefix(note, "⚠ skipped ") + "\n"
				}
			}
			nb.skipped = map[string]string{}
			return true, errText, nil
		}
		for i, msg := range bad {
			if i >= 0 && i < len(nb.cells) && !skip[i] {
				skip[i] = true
				nb.skipped[nb.cells[i].ID] = fmt.Sprintf("Cell %d: %s", i+1, msg)
			}
		}
	}
}

func (nb *Notebook) skippedNotes() []string {
	var notes []string
	for _, c := range nb.cells {
		if msg := nb.skipped[c.ID]; msg != "" {
			notes = append(notes, "⚠ skipped "+msg)
		}
	}
	return notes
}

func (nb *Notebook) build(skip map[int]bool) string {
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
	for _, full := range groups {
		var g []int // the group without skipped (broken) cells
		for _, i := range full {
			if !skip[i] {
				g = append(g, i)
			}
		}
		if len(g) == 0 {
			continue
		}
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

	return nb.start(runner, files)
}

// start runs the built program. If Windows refuses to run the new
// runner.exe (Smart App Control / an Application Control policy blocks
// unsigned programs), it runs the same code with "go run" instead, which
// is how the notebook server itself was started. (Added at the user's
// request for their own PC.)
func (nb *Notebook) start(runner string, files []string) string {
	var cmd *exec.Cmd
	if nb.useGoRun {
		cmd = exec.Command("go", append([]string{"run", "run.go", "func_map.go"}, files...)...)
	} else {
		cmd = exec.Command(runner)
	}
	cmd.Dir = nb.work
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	stderr := &bytes.Buffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		if !nb.useGoRun {
			log.Printf("cannot run %s (%v); using \"go run\" from now on", runner, err)
			nb.useGoRun = true
			return nb.start(runner, files)
		}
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

	wait := 10 * time.Second
	if nb.useGoRun {
		wait = 60 * time.Second // go run links the program first
	}
	if text, status := nb.readUntilPrompt(wait); status != "ok" {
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
		nb.kill()
	}
	for range nb.out {
	}
	nb.proc.Wait()
	msg := nb.stderr.String()
	if nb.useGoRun {
		msg = goRunExit.ReplaceAllString(msg, "") // "go run" adds "exit status 2"
	}
	nb.proc, nb.builtSig = nil, ""
	return msg
}

// kill stops the program. With "go run" the real program is a child of the
// go command, so on Windows the whole process tree is stopped.
func (nb *Notebook) kill() {
	if nb.useGoRun && runtime.GOOS == "windows" {
		exec.Command("taskkill", "/T", "/F", "/PID", fmt.Sprint(nb.proc.Process.Pid)).Run()
		return
	}
	nb.proc.Process.Kill()
}

func (nb *Notebook) stop() {
	if nb.proc == nil {
		return
	}
	nb.stdin.Close()
	nb.kill()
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
	Cell string `json:"cell"`
	Fn   string `json:"fn"`
	Name string `json:"name"`
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// runCell builds if needed and runs a cell (or one function of it).
// Call with nb.mu held. ok is false on a build error, panic or timeout.
func (nb *Notebook) runCell(cell, fn, by string) (out *CellOutput, ok bool) {
	out = &CellOutput{By: by}
	rebuilt, errText, skipped := nb.ensureBuilt(cell)
	if errText != "" {
		out.Text, out.Err = errText, true
		seen := map[string]bool{}
		for _, m := range missing.FindAllStringSubmatch(errText, -1) {
			if !seen[m[1]] {
				seen[m[1]] = true
				out.Missing = append(out.Missing, m[1])
			}
		}
		return out, false
	}
	if rebuilt {
		out.Notes = append(out.Notes, "↻ code changed, so the program was rebuilt and variables were reset")
	}
	out.Notes = append(out.Notes, skipped...) // other cells left out because of their errors

	// A function button calls just that one. Run runs the cell's plain code
	// if it has any; otherwise it calls the cell's plain functions, in order.
	// Methods (App.Try) are never called by Run: they need an object that is
	// set up first, so they only run from their own button.
	var toCall []string
	for _, f := range nb.funcs[cell] {
		if !strings.Contains(f, ".") {
			toCall = append(toCall, f)
		}
	}
	if run := nb.runs[cell]; run != "" {
		toCall = []string{run}
	}
	if fn != "" {
		toCall = []string{fn}
	}
	if len(toCall) == 0 {
		out.Notes = append(out.Notes, "✓ defined")
		return out, true
	}
	var called []string
	ok = true
	for _, f := range toCall {
		if !strings.HasPrefix(f, "__run_") {
			called = append(called, f+"()")
		}
		text, note := nb.call(f)
		out.Text += text
		if note != "" { // panic or timeout: stop here
			if !strings.HasPrefix(f, "__run_") {
				note = f + "(): " + note
			}
			out.Notes = append(out.Notes, note)
			ok = false
			break
		}
	}
	if len(called) > 0 && strings.TrimSpace(out.Text) == "" {
		out.Notes = append([]string{strings.Join(called, ", ") + " printed nothing"}, out.Notes...)
	}
	return out, ok
}

func main() {
	root := flag.String("root", ".", "project folder (with main.go and run.go)")
	addr := flag.String("addr", "localhost:8080", "address to listen on; use 0.0.0.0:8080 to share on your network")
	token := flag.String("token", "", "password needed to open the notebook (made up automatically when shared on a network)")
	flag.Parse()

	abs, _ := filepath.Abs(*root)
	for _, f := range []string{"main.go", "run.go"} {
		if _, err := os.Stat(filepath.Join(abs, f)); err != nil {
			log.Fatalf("%s not found in %s, so run this from the project folder: go run ./web", f, abs)
		}
	}
	nb := &Notebook{root: abs, work: filepath.Join(abs, "web", "work"), outputs: map[string]*CellOutput{}}
	os.MkdirAll(nb.work, 0755)
	nb.load()

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	})

	mux.HandleFunc("/api/events", nb.handleEvents)
	mux.HandleFunc("/api/op", nb.handleOp)
	mux.HandleFunc("/api/download", nb.handleDownload)
	mux.HandleFunc("/api/script", nb.handleScript)
	mux.HandleFunc("/api/import", nb.handleImport)
	mux.HandleFunc("/api/libs", nb.handleLibs)
	mux.HandleFunc("/api/libs/remove", nb.handleLibRemove)

	mux.HandleFunc("/api/run", func(w http.ResponseWriter, r *http.Request) {
		var req runReq
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad json", 400)
			return
		}
		by := cleanName(req.Name)
		hub.send("running", map[string]string{"id": req.Cell, "by": by})
		nb.mu.Lock()
		defer nb.mu.Unlock()
		out, ok := nb.runCell(req.Cell, req.Fn, by)
		nb.execCount++
		out.Count = nb.execCount
		nb.outputs[req.Cell] = out
		hub.send("output", map[string]any{"id": req.Cell, "out": out})
		hub.send("state", nb.state()) // the function buttons may have changed
		writeJSON(w, map[string]any{"ok": ok, "out": out})
	})

	// Install a library: runs "go get <pkg>" in the project folder.
	mux.HandleFunc("/api/get", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Pkg  string `json:"pkg"`
			Name string `json:"name"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad json", 400)
			return
		}
		pkg := strings.TrimSpace(req.Pkg)
		if !validPkg.MatchString(pkg) {
			writeJSON(w, map[string]any{"ok": false, "output": "not a valid package path: " + pkg})
			return
		}
		if !strings.Contains(pkg, "@") {
			pkg += "@latest"
		}
		hub.send("notice", cleanName(req.Name)+" is installing "+pkg+"…")
		nb.mu.Lock()
		defer nb.mu.Unlock()
		out, err := goCmd(nb.root, "get", pkg)
		nb.builtSig = "" // rebuild on the next run
		if out == "" && err == nil {
			out = "already installed: " + pkg
		}
		if err == nil {
			hub.send("notice", cleanName(req.Name)+" installed "+pkg)
			hub.send("libs", true)
		}
		writeJSON(w, map[string]any{"ok": err == nil, "output": out})
	})

	mux.HandleFunc("/api/restart", func(w http.ResponseWriter, r *http.Request) {
		nb.mu.Lock()
		defer nb.mu.Unlock()
		nb.stop()
		hub.send("notice", cleanName(r.URL.Query().Get("name"))+" restarted the program, so variables are reset")
		writeJSON(w, map[string]any{"ok": true})
	})

	// Shared on a network? Then a token is required, so only people you give
	// the link to can run code on this computer.
	host := strings.Split(*addr, ":")[0]
	local := host == "localhost" || host == "127.0.0.1"
	if !local && *token == "" {
		*token = randomToken()
	}
	link := "http://" + *addr
	if !local {
		link = "http://<this computer's IP>:" + strings.TrimPrefix(*addr, host+":")
	}
	if *token != "" {
		link += "/?token=" + *token
	}
	fmt.Printf("Go Notebook running at %s\n", link)
	if !local {
		fmt.Println("Anyone with this link can run code on this computer. Share it only with people you trust.")
	}
	log.Fatal(http.ListenAndServe(*addr, requireToken(*token, mux)))
}
