# Go Notebook

A Jupyter-style notebook for Go that runs in the browser.

```
go run ./web
```

Then open http://localhost:8080.

## Writing cells

- Plain code (`x := 2`, `fmt.Println(x)`) runs when you press **Run** (Shift+Enter).
- A value on the last line is printed.
- `func`, `type`, `var` and `const` are shared by every cell. Use `var` for values other cells need.
- `fmt`, `strings`, `math`, `time` and other common packages are imported automatically.
- Every function `func name() { }` gets a button that calls it. A cell that holds only functions calls them all when you press Run.
- Methods like `func (a *App) Try() { }` are called on a shared `AppInstance`.
- **⛓ join** puts a cell in the same file as the cell above, so it shares that cell's imports.
- If another cell has a compile error, it is skipped (with a note), so the cell you run still works.

## Libraries

Click **📦 Add library** and enter a package such as `gonum.org/v1/gonum/mat`, or click **📦 Install** on a "missing package" error. This runs `go get` in the project folder.

## Sharing

- **⬇ Download** saves the notebook (cells and outputs) as a `.gonb` file. **⬆ Open** loads one, or a `.go` file as one cell. You can also drag a file onto the page.
- **Working together:** start with `go run ./web -addr 0.0.0.0:8080`. The server prints a link with a password (`?token=...`) for people on your network. Everyone sees edits, runs and outputs live.

## How it works

| File | Role |
|---|---|
| `main.go` | Generator: scans Go files for functions and writes `func_map.go` |
| `run.go` | Runner: reads a function name at the `Func -> ` prompt and calls it from `FuncMap` |
| `web/server.go` | Web server: writes cells to `web/work/`, runs the generator, builds and drives the runner |
| `web/cells.go` | Splits cells into declarations and statements, adds imports |
| `web/index.html` | The notebook page |

The program stays running between calls, so variables keep their values until you change some code.

## Using the generator on its own

```
go build -o gen.exe main.go
.\gen.exe test.go
go run run.go func_map.go test.go
```

> ⚠️ The notebook runs any code typed into it. Run it only on your own machine, and don't expose its port publicly.
