package main

// Live collaboration: several people can open the same notebook.
//
//   - Every open page keeps a connection to /api/events (Server-Sent Events).
//   - Edits are sent as small operations (/api/op: set, add, del, move), so
//     two people editing different cells never overwrite each other.
//   - After every change the server sends the new notebook to every page;
//     outputs of runs are sent to everyone too.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// CellOutput is what a cell shows under its code after a run.
type CellOutput struct {
	Text    string   `json:"text"`
	Notes   []string `json:"notes,omitempty"`
	Err     bool     `json:"err,omitempty"`
	Missing []string `json:"missing,omitempty"` // packages that can be installed
	Count   int      `json:"count"`             // [n] execution counter
	By      string   `json:"by,omitempty"`      // who ran it
}

type client struct {
	ch   chan []byte
	name string
}

type Hub struct {
	mu      sync.Mutex
	clients map[*client]bool
}

var hub = &Hub{clients: map[*client]bool{}}

// send delivers an event to every open page.
func (h *Hub) send(event string, data any) {
	b, _ := json.Marshal(data)
	msg := []byte("event: " + event + "\ndata: " + string(b) + "\n\n")
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		select {
		case c.ch <- msg:
		default: // that page is too slow; it gets the next full state
		}
	}
}

func (h *Hub) names() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var n []string
	for c := range h.clients {
		n = append(n, c.name)
	}
	sort.Strings(n)
	return n
}

// state is the whole notebook as sent to the pages. Call with nb.mu held.
func (nb *Notebook) state() map[string]any {
	funcs := nb.rawFuncs()
	if nb.proc != nil && nb.builtSig == signature(nb.cells) {
		funcs = nb.funcs
	}
	return map[string]any{"version": nb.version, "cells": nb.cells, "funcs": funcs}
}

func cleanName(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 30 {
		s = s[:30]
	}
	if s == "" {
		s = "Guest"
	}
	return s
}

func (nb *Notebook) handleEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", 500)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")

	c := &client{ch: make(chan []byte, 256), name: cleanName(r.URL.Query().Get("name"))}
	hub.mu.Lock()
	hub.clients[c] = true
	hub.mu.Unlock()
	hub.send("presence", hub.names())
	defer func() {
		hub.mu.Lock()
		delete(hub.clients, c)
		hub.mu.Unlock()
		hub.send("presence", hub.names())
	}()

	// First message: the full notebook and all outputs.
	nb.mu.Lock()
	snap, _ := json.Marshal(map[string]any{"state": nb.state(), "outputs": nb.outputs})
	nb.mu.Unlock()
	fmt.Fprintf(w, "event: hello\ndata: %s\n\n", snap)
	fl.Flush()

	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case msg := <-c.ch:
			w.Write(msg)
			fl.Flush()
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			fl.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

type opReq struct {
	Op    string  `json:"op"` // set | add | del | move
	ID    string  `json:"id"`
	Code  *string `json:"code"`
	Join  *bool   `json:"join"`
	After string  `json:"after"` // add: insert after this cell ("" = at the end)
	Dir   int     `json:"dir"`   // move: -1 up, +1 down
	By    string  `json:"by"`    // page id, so a page can ignore its own echo
	Name  string  `json:"name"`
}

func (nb *Notebook) handleOp(w http.ResponseWriter, r *http.Request) {
	var op opReq
	if json.NewDecoder(r.Body).Decode(&op) != nil || op.ID == "" {
		http.Error(w, "bad op", 400)
		return
	}
	nb.mu.Lock()
	defer nb.mu.Unlock()

	idx := -1
	for i, c := range nb.cells {
		if c.ID == op.ID {
			idx = i
		}
	}
	switch op.Op {
	case "set":
		if idx < 0 {
			break
		}
		if op.Code != nil {
			nb.cells[idx].Code = *op.Code
			hub.send("editing", map[string]string{"id": op.ID, "by": op.By, "name": cleanName(op.Name)})
		}
		if op.Join != nil {
			nb.cells[idx].Join = *op.Join
		}
	case "add":
		if idx >= 0 {
			break // already there
		}
		c := Cell{ID: op.ID}
		if op.Code != nil {
			c.Code = *op.Code
		}
		if op.Join != nil {
			c.Join = *op.Join
		}
		at := len(nb.cells)
		for i, x := range nb.cells {
			if x.ID == op.After {
				at = i + 1
			}
		}
		nb.cells = append(nb.cells[:at], append([]Cell{c}, nb.cells[at:]...)...)
	case "del":
		if idx >= 0 {
			nb.cells = append(nb.cells[:idx], nb.cells[idx+1:]...)
			delete(nb.outputs, op.ID)
		}
	case "move":
		j := idx + op.Dir
		if idx >= 0 && j >= 0 && j < len(nb.cells) {
			nb.cells[idx], nb.cells[j] = nb.cells[j], nb.cells[idx]
		}
	default:
		http.Error(w, "unknown op", 400)
		return
	}
	nb.version++
	nb.save()
	st := nb.state()
	st["by"] = op.By
	hub.send("state", st)
	writeJSON(w, map[string]any{"ok": true, "version": nb.version})
}

// ---------- access token (needed when the notebook is shared on a network) ----------

func randomToken() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// requireToken lets a request through if it carries ?token=... or the cookie
// that the first visit with the token sets.
func requireToken(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("token") == token {
			http.SetCookie(w, &http.Cookie{Name: "nbtoken", Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
			next.ServeHTTP(w, r)
			return
		}
		if ck, err := r.Cookie("nbtoken"); err == nil && ck.Value == token {
			next.ServeHTTP(w, r)
			return
		}
		http.Error(w, "This notebook needs the link with ?token=... (ask the person running it)", http.StatusUnauthorized)
	})
}

// ---------- download / open a notebook file ----------

// notebookFile is what a .gonb file holds.
type notebookFile struct {
	Format  string                 `json:"format"` // "go-notebook"
	Version int                    `json:"version"`
	Cells   []Cell                 `json:"cells"`
	Outputs map[string]*CellOutput `json:"outputs,omitempty"`
}

func (nb *Notebook) handleDownload(w http.ResponseWriter, r *http.Request) {
	nb.mu.Lock()
	f := notebookFile{Format: "go-notebook", Version: 1, Cells: nb.cells, Outputs: nb.outputs}
	data, _ := json.MarshalIndent(f, "", "  ")
	nb.mu.Unlock()
	name := "notebook-" + time.Now().Format("2006-01-02") + ".gonb"
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Write(data)
}

// handleImport replaces the notebook (for everyone) with an uploaded one.
func (nb *Notebook) handleImport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		notebookFile
		Name string `json:"name"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 5<<20)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Cells) == 0 {
		http.Error(w, "not a notebook file", 400)
		return
	}
	// Fresh, unique ids; keep each cell's output with it.
	cells := make([]Cell, 0, len(req.Cells))
	outputs := map[string]*CellOutput{}
	for _, c := range req.Cells {
		id := "c" + randomToken()
		if o := req.Outputs[c.ID]; o != nil && c.ID != "" {
			outputs[id] = o
		}
		cells = append(cells, Cell{ID: id, Code: c.Code, Join: c.Join})
	}

	nb.mu.Lock()
	defer nb.mu.Unlock()
	nb.cells, nb.outputs = cells, outputs
	nb.version++
	nb.save()
	hub.send("state", nb.state())
	hub.send("outputs", nb.outputs)
	hub.send("notice", cleanName(req.Name)+" opened a notebook file ("+plural(len(cells), "cell")+")")
	writeJSON(w, map[string]any{"ok": true})
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprint(n) + " " + word + "s"
}

// handleScript downloads the notebook as one runnable Go file.
func (nb *Notebook) handleScript(w http.ResponseWriter, r *http.Request) {
	nb.mu.Lock()
	cells := append([]Cell(nil), nb.cells...)
	nb.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="script.go"`)
	w.Write(buildScript(cells))
}
