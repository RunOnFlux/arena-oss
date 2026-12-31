// Command site builds FluxArena's docs site (arena plan P2.10 T28, D46 to D48): plain files, from the guides in docs/, the
// contract's specifications and the arena CLI's own help. `make docs` runs it, `make docs-serve` also shows the result.
//
//	go run . -out ../../bin/docs [-base /docs/] [-serve 127.0.0.1:8790]
package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	root := flag.String("root", "../..", "the arena-oss checkout")
	out := flag.String("out", "../../bin/docs", "the folder to write; what is in it is replaced")
	base := flag.String("base", "/", "the folder of its address the site will stand in, such as /docs/: only the page for a wrong address needs it")
	serve := flag.String("serve", "", "also serve the site at this address, such as 127.0.0.1:8790")
	flag.Parse()
	if err := run(*root, *out, *base, *serve); err != nil {
		fmt.Fprintln(os.Stderr, "site:", err)
		os.Exit(1)
	}
}

func run(root, out, base, serve string) error {
	if !strings.HasPrefix(base, "/") || !strings.HasSuffix(base, "/") {
		return fmt.Errorf("-base %q starts and ends with a slash", base)
	}
	s, err := newSite(root, base)
	if err != nil {
		return err
	}
	if err := s.write(out); err != nil {
		return err
	}
	fmt.Printf("%s: %d pages\n", filepath.Clean(out), len(s.pages))
	if serve == "" {
		return nil
	}
	fmt.Printf("open http://%s%s\n", serve, base)
	srv := &http.Server{Addr: serve, Handler: handler(out, base), ReadHeaderTimeout: 5 * time.Second}
	return srv.ListenAndServe()
}

// handler serves the built site as a plain host of files does, with its own page for a wrong address.
func handler(dir, base string) http.Handler {
	files := http.FileServer(http.Dir(dir))
	return http.StripPrefix(strings.TrimSuffix(base, "/"), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache") // built again a moment ago, perhaps
		if strings.HasSuffix(r.URL.Path, ".md") {
			w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		}
		if _, err := fs.Stat(os.DirFS(dir), strings.Trim(r.URL.Path+".", "/.")); r.URL.Path != "/" && errors.Is(err, fs.ErrNotExist) {
			page, err := os.ReadFile(filepath.Join(dir, "404.html")) //nolint:gosec // the site's own
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write(page)
			return
		}
		files.ServeHTTP(w, r)
	}))
}
