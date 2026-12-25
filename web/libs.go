package main

// The library manager: list what's installed (from go.mod) and remove libraries.

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

type lib struct {
	Path    string `json:"path"`
	Version string `json:"version"`
}

// requires reads the "require" entries of go.mod.
func requires(gomod string) []lib {
	data, err := os.ReadFile(gomod)
	if err != nil {
		return nil
	}
	var out []lib
	inBlock := false
	for _, line := range strings.Split(string(data), "\n") {
		t := strings.TrimSpace(line)
		if i := strings.Index(t, "//"); i >= 0 {
			t = strings.TrimSpace(t[:i])
		}
		switch {
		case t == "require (":
			inBlock = true
			continue
		case inBlock && t == ")":
			inBlock = false
			continue
		case strings.HasPrefix(t, "require "):
			t = strings.TrimSpace(strings.TrimPrefix(t, "require "))
		case !inBlock:
			continue
		}
		if f := strings.Fields(t); len(f) == 2 {
			out = append(out, lib{Path: f[0], Version: f[1]})
		}
	}
	return out
}

// libraries splits go.mod's requirements into the ones you added and the
// ones that only came along as dependencies of those (using "go mod graph").
func (nb *Notebook) libraries() (added, deps []lib) {
	all := requires(filepath.Join(nb.root, "go.mod"))
	pulled := map[string]bool{}
	if graph, err := goCmd(nb.root, "mod", "graph"); err == nil {
		for _, line := range strings.Split(graph, "\n") {
			f := strings.Fields(line)
			if len(f) != 2 || !strings.Contains(f[0], "@") {
				continue // edges from the main module itself
			}
			pulled[strings.Split(f[1], "@")[0]] = true
		}
	}
	for _, l := range all {
		if pulled[l.Path] {
			deps = append(deps, l)
		} else {
			added = append(added, l)
		}
	}
	return added, deps
}

func (nb *Notebook) handleLibs(w http.ResponseWriter, r *http.Request) {
	nb.mu.Lock()
	added, deps := nb.libraries()
	nb.mu.Unlock()
	if added == nil {
		added = []lib{}
	}
	if deps == nil {
		deps = []lib{}
	}
	writeJSON(w, map[string]any{"libs": added, "deps": deps})
}

// handleLibRemove runs "go get <module>@none", which takes it out of go.mod.
func (nb *Notebook) handleLibRemove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
		Name string `json:"name"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || !validPkg.MatchString(req.Path) || strings.Contains(req.Path, "@") {
		http.Error(w, "bad library path", 400)
		return
	}
	nb.mu.Lock()
	defer nb.mu.Unlock()
	out, err := goCmd(nb.root, "get", req.Path+"@none")
	nb.builtSig = "" // rebuild on the next run
	if err == nil {
		hub.send("notice", cleanName(req.Name)+" removed "+req.Path)
		hub.send("libs", true)
	}
	writeJSON(w, map[string]any{"ok": err == nil, "output": out})
}
