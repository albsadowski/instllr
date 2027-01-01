// Command fixture is the synthetic app, worker and GitHub API used by the
// disposable VM tests. It reports hashes of credentials, never their values.
package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: fixture serve ADDR [ARG...] | work FILE | crash | github DIR")
	}
	switch os.Args[1] {
	case "serve":
		http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { json.NewEncoder(w).Encode(report()) })
		log.Fatal(http.ListenAndServe(os.Args[2], nil))
	case "work":
		data, _ := json.Marshal(report())
		if err := os.WriteFile(os.Args[2], data, 0644); err != nil {
			log.Fatal(err)
		}
		for {
			time.Sleep(time.Hour)
		}
	case "crash":
		log.Fatal("crashing on purpose")
	case "github":
		log.Fatal(http.ListenAndServe("127.0.0.1:9000", github(os.Args[2])))
	}
}

func report() map[string]any {
	creds := map[string]string{}
	dir := os.Getenv("CREDENTIALS_DIRECTORY")
	if dir != "" {
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			data, err := os.ReadFile(filepath.Join(dir, f.Name()))
			if err != nil {
				creds[f.Name()] = err.Error()
				continue
			}
			creds[f.Name()] = fmt.Sprintf("%x", sha256.Sum256(data))
		}
	}
	return map[string]any{"pid": os.Getpid(), "uid": os.Getuid(), "args": os.Args[1:], "greeting": os.Getenv("GREETING"), "credentials": creds}
}

// github serves DIR/owner/repo/TAG/app.tar.xz; the file "latest" names a tag.
func github(dir string) http.Handler {
	assets := map[string]string{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if p[0] == "rate_limit" {
			return
		}
		if len(p) < 5 {
			http.NotFound(w, r)
			return
		}
		repo := filepath.Join(dir, p[1], p[2])
		var tag string
		switch p[4] {
		case "assets":
			http.ServeFile(w, r, assets[p[5]])
			return
		case "latest":
			data, _ := os.ReadFile(filepath.Join(repo, "latest"))
			tag = strings.TrimSpace(string(data))
		case "tags":
			tag = p[5]
		}
		file := filepath.Join(repo, tag, "app.tar.xz")
		info, err := os.Stat(file)
		if tag == "" || err != nil {
			http.NotFound(w, r)
			return
		}
		sum := sha256.Sum256([]byte(file))
		id := int(sum[0])<<16 | int(sum[1])<<8 | int(sum[2])
		assets[fmt.Sprint(id)] = file
		json.NewEncoder(w).Encode(map[string]any{"id": id, "tag_name": tag,
			"assets": []map[string]any{{"id": id, "name": "app.tar.xz", "size": info.Size()}}})
	})
}
