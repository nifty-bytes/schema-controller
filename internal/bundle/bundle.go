// Package bundle unpacks the db/ folder CI sends and checks it before pgschema reads it.
package bundle

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Entry files, in order of preference: modular (pgschema dump --multi-file) first.
var entries = []string{"schema/main.sql", "schema.sql"}

const (
	// TimescaleFile holds idempotent TimescaleDB statements run after every apply.
	TimescaleFile = "timescale.sql"
	// ConfigFile is pgschema's own config ([ignore] rules), read from the bundle root.
	ConfigFile = "pgschema.toml"

	maxFiles = 2000
)

// Bundle is an unpacked db/ folder.
type Bundle struct {
	// Dir is the folder the files were written to; pgschema runs in it.
	Dir string
	// Entry is the schema entry file relative to Dir.
	Entry string
	// Timescale is true when timescale.sql is present.
	Timescale bool
	Files     int
}

// Error is a problem with the bundle's contents, reported back to CI.
type Error struct{ Problems []string }

func (e *Error) Error() string { return "invalid schema bundle: " + strings.Join(e.Problems, "; ") }

// include matches psql include meta-commands at the start of a line. pgschema
// follows \i; the others are refused so nothing is silently skipped.
var include = regexp.MustCompile(`^\s*\\(i|ir|include|include_relative)\s+(.+?)\s*;?\s*$`)

// Extract unpacks a gzipped tar into dir (which must exist and be empty) and
// validates it. maxBytes caps the unpacked size.
func Extract(data []byte, dir string, maxBytes int64) (*Bundle, error) {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, &Error{Problems: []string{"bundle is not gzip: " + err.Error()}}
	}
	tr := tar.NewReader(zr)
	var total int64
	files := map[string]bool{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, &Error{Problems: []string{"bundle is not a valid tar: " + err.Error()}}
		}
		name, ok := cleanName(h.Name)
		if !ok {
			return nil, &Error{Problems: []string{fmt.Sprintf("path %q leaves the bundle", h.Name)}}
		}
		if name == "" {
			continue // "./"
		}
		if name == ".env" || name == ".pgschema" || strings.HasPrefix(name, ".pgschema/") {
			// pgschema loads ./.env into its environment; .pgschema/ is where plans are written.
			return nil, &Error{Problems: []string{fmt.Sprintf("%s is not allowed in db/", name)}}
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(name)), 0o755); err != nil {
				return nil, err
			}
			continue
		case tar.TypeReg:
		default:
			return nil, &Error{Problems: []string{fmt.Sprintf("%s: only regular files and folders are allowed", name)}}
		}
		if len(files) >= maxFiles {
			return nil, &Error{Problems: []string{fmt.Sprintf("more than %d files", maxFiles)}}
		}
		total += h.Size
		if total > maxBytes {
			return nil, &Error{Problems: []string{fmt.Sprintf("unpacked bundle is larger than %d bytes", maxBytes)}}
		}
		dst := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return nil, &Error{Problems: []string{fmt.Sprintf("%s: %v", name, err)}}
		}
		_, err = io.Copy(f, io.LimitReader(tr, h.Size))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, err
		}
		files[name] = true
	}

	b := &Bundle{Dir: dir, Files: len(files), Timescale: files[TimescaleFile]}
	for _, e := range entries {
		if files[e] {
			b.Entry = e
			break
		}
	}
	if b.Entry == "" {
		return nil, &Error{Problems: []string{"no schema: add db/schema/main.sql (or db/schema.sql)"}}
	}
	if problems := checkIncludes(dir, files); len(problems) > 0 {
		return nil, &Error{Problems: problems}
	}
	return b, nil
}

// cleanName returns the slash path relative to the bundle root, or false when
// it is absolute or climbs out of it.
func cleanName(name string) (string, bool) {
	name = strings.TrimPrefix(filepath.ToSlash(name), "./")
	if name == "" || name == "." {
		return "", true
	}
	if path.IsAbs(name) || strings.Contains(name, `\`) {
		return "", false
	}
	c := path.Clean(name)
	if c == ".." || strings.HasPrefix(c, "../") {
		return "", false
	}
	return c, true
}

// checkIncludes refuses \i paths that are absolute or contain "..", and psql
// include commands other than \i.
func checkIncludes(dir string, files map[string]bool) []string {
	var problems []string
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if !strings.HasSuffix(name, ".sql") {
			continue
		}
		f, err := os.Open(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		s := bufio.NewScanner(f)
		s.Buffer(make([]byte, 64*1024), 1<<20)
		for line := 1; s.Scan(); line++ {
			m := include.FindStringSubmatch(s.Text())
			if m == nil {
				continue
			}
			where := fmt.Sprintf("%s:%d", name, line)
			if m[1] != "i" {
				problems = append(problems, fmt.Sprintf(`%s: \%s is not supported, use \i`, where, m[1]))
				continue
			}
			p := strings.Trim(m[2], `'"`)
			if path.IsAbs(p) || filepath.IsAbs(p) || strings.Contains(p, `\`) || slices.Contains(strings.Split(p, "/"), "..") {
				problems = append(problems, fmt.Sprintf(`%s: \i %s must be a path inside db/ without ".."`, where, p))
			}
			if name == TimescaleFile {
				problems = append(problems, fmt.Sprintf(`%s: timescale.sql runs as plain SQL and can't use \i`, where))
			}
		}
		f.Close()
		if err := s.Err(); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", name, err))
		}
	}
	return problems
}
