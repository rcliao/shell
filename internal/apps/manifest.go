// Package apps publishes small web apps an agent writes for the family
// (docs/DESIGN-AGENT-APPS.md): a folder with an app.json and static files,
// uploaded to the apps host, which serves them behind the family login and
// keeps their shared data. The daemon learns what people did on a page by
// asking the host for new events.
package apps

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ManifestFile is the file in an app's folder that declares it.
const ManifestFile = "app.json"

// Manifest is an app's declaration, read from app.json in its folder.
type Manifest struct {
	Name    string          `json:"name"`
	Static  string          `json:"static"`            // folder inside the app's folder whose files are published
	Viewers []string        `json:"viewers,omitempty"` // persons who may open the app; empty = everyone known
	Backend json.RawMessage `json:"backend,omitempty"` // refused: see LoadManifest
}

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// LoadManifest reads and checks dir/app.json. dir must be absolute. Errors
// name the field at fault, since the agent that wrote the file reads them.
func LoadManifest(dir string) (Manifest, error) {
	var m Manifest
	if !filepath.IsAbs(dir) {
		return m, fmt.Errorf("dir must be an absolute path, got %q", dir)
	}
	raw, err := os.ReadFile(filepath.Join(dir, ManifestFile))
	if err != nil {
		return m, fmt.Errorf("cannot read %s in %s: %v", ManifestFile, dir, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return m, fmt.Errorf("%s: %v (fields: name, static, viewers)", ManifestFile, err)
	}
	if !nameRe.MatchString(m.Name) {
		return m, fmt.Errorf(`%s: "name" must be 1-32 characters of a-z, 0-9 and "-", starting with a letter or digit; got %q`, ManifestFile, m.Name)
	}
	if len(m.Backend) > 0 {
		return m, fmt.Errorf(`%s: "backend" is not supported: apps are static files on the apps host, which cannot run a server. `+
			`Use the built-in calls from the page instead (_shell/data for shared storage, _shell/event to tell the agent), and remove "backend"`, ManifestFile)
	}
	if m.Static == "" {
		return m, fmt.Errorf(`%s: needs "static": the folder inside the app's folder that holds index.html`, ManifestFile)
	}
	if _, err := StaticRoot(dir, m.Static); err != nil {
		return m, fmt.Errorf(`%s: "static": %v`, ManifestFile, err)
	}
	for _, v := range m.Viewers {
		if strings.TrimSpace(v) == "" {
			return m, fmt.Errorf(`%s: "viewers" has an empty entry`, ManifestFile)
		}
	}
	return m, nil
}

// StaticRoot resolves an app's static folder and refuses one that is not a
// real folder strictly inside the app's folder: the app folder itself would
// publish app.json and whatever else sits beside it, and a symlink could
// publish anything on the machine.
func StaticRoot(dir, static string) (string, error) {
	if static == "" {
		return "", errors.New("is empty")
	}
	if filepath.IsAbs(static) {
		return "", fmt.Errorf("must be a folder inside the app's folder, not an absolute path (%q)", static)
	}
	clean := filepath.Clean(static)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("must be a folder inside the app's folder, not the folder itself or one above it (%q)", static)
	}
	base, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("app folder: %v", err)
	}
	root, err := filepath.EvalSymlinks(filepath.Join(base, clean))
	if err != nil {
		return "", fmt.Errorf("folder %q not found: %v", static, err)
	}
	if !strings.HasPrefix(root, base+string(filepath.Separator)) {
		return "", fmt.Errorf("folder %q leads outside the app's folder", static)
	}
	fi, err := os.Stat(root)
	if err != nil || !fi.IsDir() {
		return "", fmt.Errorf("%q is not a folder", static)
	}
	return root, nil
}

// Upload limits, matched by the host.
const (
	MaxFileBytes = 20 << 20
	MaxFiles     = 1000
)

// pathRe is what the host accepts as a published file path.
var pathRe = regexp.MustCompile(`^[A-Za-z0-9._ ()@+,=~/-]{1,300}$`)

// LocalFile is one file of an app's static folder.
type LocalFile struct {
	Path string // relative, with forward slashes
	Abs  string
	Sha  string // SHA-256, hex
	Size int64
}

// ScanStatic lists the files to publish from root. Dotfiles and dot folders
// are left out and counted in skipped. Anything that could publish a file
// from outside the folder, or that the host would refuse, is an error that
// names the file: a deploy must not quietly publish less than the folder.
func ScanStatic(root string) (files []LocalFile, skipped int, err error) {
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if p == root {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(d.Name(), ".") {
			skipped++
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink; copy the file into the folder instead (a link could publish a file from anywhere on this machine)", rel)
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", rel)
		}
		if !pathRe.MatchString(rel) {
			return fmt.Errorf("%s cannot be published: file names may use letters, digits, spaces and . _ - ( ) @ + , = ~ only", rel)
		}
		if len(files) >= MaxFiles {
			return fmt.Errorf("the folder holds more than %d files, the most an app may publish", MaxFiles)
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		h := sha256.New()
		n, err := io.Copy(h, io.LimitReader(f, MaxFileBytes+1))
		if err != nil {
			return fmt.Errorf("%s: %v", rel, err)
		}
		if n > MaxFileBytes {
			return fmt.Errorf("%s is larger than %d MB, the most one file may be", rel, MaxFileBytes>>20)
		}
		files = append(files, LocalFile{Path: rel, Abs: p, Sha: hex.EncodeToString(h.Sum(nil)), Size: n})
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	has := false
	for _, f := range files {
		if f.Path == "index.html" {
			has = true
		}
	}
	if !has {
		return nil, 0, errors.New("the static folder has no index.html, so the app's link would show nothing")
	}
	return files, skipped, nil
}
