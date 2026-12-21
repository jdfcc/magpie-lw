// Command forkfeed writes the update feed and release notes list for a fork
// release from the files it is about to publish.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/yetone/magpie/internal/update"
)

type githubRelease struct {
	TagName string `json:"tag_name"`
	Body    string `json:"body"`
	HTMLURL string `json:"html_url"`
	Draft   bool   `json:"draft"`
}

func main() {
	dist := flag.String("dist", "dist", "directory holding the release files")
	version := flag.String("version", "", "fork release version, without v")
	tag := flag.String("tag", "", "fork release tag")
	repo := flag.String("repo", "", "owner/repo publishing the release")
	web := flag.String("web", "https://github.com", "GitHub web base URL")
	notesFile := flag.String("notes-file", "", "markdown release notes")
	releasesJSON := flag.String("releases-json", "", "GitHub releases API response for notes.json")
	out := flag.String("out", "", "latest.json path")
	notesOut := flag.String("notes-out", "", "notes.json path")
	flag.Parse()

	if *version == "" || *tag == "" || *repo == "" || *out == "" {
		fail("-version, -tag, -repo and -out are required")
	}
	if *notesFile == "" {
		fail("-notes-file is required")
	}

	notes, err := os.ReadFile(*notesFile)
	if err != nil {
		fail("read notes: %v", err)
	}
	entries, err := os.ReadDir(*dist)
	if err != nil {
		fail("read dist: %v", err)
	}
	base := strings.TrimRight(*web, "/") + "/" + *repo + "/releases/download/" + url.PathEscape(*tag) + "/"
	assets := map[string]update.Asset{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "magpie-") {
			continue
		}
		path := filepath.Join(*dist, name)
		b, err := os.ReadFile(path)
		if err != nil {
			fail("read %s: %v", name, err)
		}
		sum := sha256.Sum256(b)
		u := base + url.PathEscape(name)
		assets[name] = update.Asset{
			URL:    u,
			GitHub: u,
			Size:   int64(len(b)),
			SHA256: hex.EncodeToString(sum[:]),
		}
	}
	if len(assets) == 0 {
		fail("no magpie-* release files in %s", *dist)
	}

	sums, err := os.ReadFile(filepath.Join(*dist, "SHA256SUMS"))
	if err != nil {
		fail("read SHA256SUMS: %v", err)
	}
	signed := checksums(string(sums))
	for name, asset := range assets {
		want, ok := signed[name]
		if !ok {
			fail("SHA256SUMS does not name %s", name)
		}
		if !strings.EqualFold(want, asset.SHA256) {
			fail("SHA256SUMS says %s is %s, files have %s", name, want, asset.SHA256)
		}
	}
	sig, err := os.ReadFile(filepath.Join(*dist, "SHA256SUMS.sig"))
	if err != nil {
		fail("read SHA256SUMS.sig: %v", err)
	}
	if strings.TrimSpace(string(sig)) == "" {
		fail("SHA256SUMS.sig is empty")
	}

	page := strings.TrimRight(*web, "/") + "/" + *repo + "/releases/tag/" + url.PathEscape(*tag)
	rel := update.Release{
		Version: *version,
		Notes:   string(notes),
		URL:     page,
		Assets:  assets,
		Signed:  &update.Signed{Sums: string(sums), Sig: strings.TrimSpace(string(sig))},
	}
	writeJSON(*out, rel)

	if *notesOut != "" {
		notesList := []update.Note{{Version: *version, Notes: string(notes), URL: page}}
		if *releasesJSON != "" {
			b, err := os.ReadFile(*releasesJSON)
			if err != nil {
				fail("read releases JSON: %v", err)
			}
			var old []githubRelease
			if err := json.Unmarshal(b, &old); err != nil {
				fail("parse releases JSON: %v", err)
			}
			for _, r := range old {
				v := strings.TrimPrefix(strings.TrimSpace(r.TagName), "v")
				if r.Draft || v == "" || v == *version {
					continue
				}
				notesList = append(notesList, update.Note{Version: v, Notes: r.Body, URL: r.HTMLURL})
			}
		}
		writeJSON(*notesOut, struct {
			Releases []update.Note `json:"releases"`
		}{Releases: notesList})
	}
}

func checksums(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		if b, err := hex.DecodeString(f[0]); err != nil || len(b) != sha256.Size {
			continue
		}
		out[strings.TrimPrefix(f[1], "*")] = strings.ToLower(f[0])
	}
	return out
}

func writeJSON(path string, v any) {
	f, err := os.Create(path)
	if err != nil {
		fail("create %s: %v", path, err)
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		f.Close()
		fail("write %s: %v", path, err)
	}
	if err := f.Close(); err != nil {
		fail("close %s: %v", path, err)
	}
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "forkfeed: "+format+"\n", args...)
	os.Exit(1)
}
