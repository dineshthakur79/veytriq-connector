//go:build !files

package main

import "context"

// The seam for reading files, standard download (databases only, no build tag). The separate "connector for files"
// download is built with `-tags files`, which replaces this file with filespart_files.go: it embeds the Node part
// (payload/files.zip, packed in Veytriq's own repository) and defines the same names: worker, filesPart, filesPartAvailable,
// fileBody, startFile, mergeFile, filesNotReady. The standard download never contains Node. main.go only talks to
// the names above.
//
// Here every file action answers with filesNotReady.

const filesNotReady = "This download connects databases. To read an Access, Excel, FoxPro or CSV file, download the connector for files instead."

// filesPartAvailable says whether this build can read files. The page disables the file choice when it is false.
func filesPartAvailable() bool { return false }

type worker struct{}

var filesPart = &worker{}

func (w *worker) alive() bool { return false }

// ensure returns a plain sentence when files cannot be read, and "" when they can.
func (w *worker) ensure() string { return filesNotReady }

func (w *worker) stop() {}

func (w *worker) call(ctx context.Context, method, path string, body map[string]any) (int, map[string]any, error) {
	return 200, map[string]any{"ok": false, "said": filesNotReady}, nil
}

func fileBody(s Settings) map[string]any {
	return map[string]any{"place": "file", "path": s.Path, "url": s.URL, "key": s.Key, "label": s.Label}
}

// startFile runs at start-up and after connecting a saved file; for now it only records why nothing is read.
func startFile(s Settings) {
	state.Lock()
	state.said, state.problem = filesNotReady, filesNotReady
	state.Unlock()
	note("The saved file was not read: " + filesNotReady)
}

// mergeFile adds what the file reader says to what the page is shown. Nothing to add yet.
func mergeFile(ctx context.Context, out map[string]any) {}
