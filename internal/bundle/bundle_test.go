package bundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"strings"
	"testing"
)

type file struct {
	name, body string
	typ        byte
}

func tgz(t *testing.T, files ...file) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, f := range files {
		typ := f.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		h := &tar.Header{Name: f.name, Mode: 0o644, Typeflag: typ, Size: int64(len(f.body))}
		if typ != tar.TypeReg {
			h.Size = 0
			h.Linkname = "/etc/passwd"
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			tw.Write([]byte(f.body))
		}
	}
	tw.Close()
	zw.Close()
	return buf.Bytes()
}

func TestExtract(t *testing.T) {
	cases := []struct {
		name    string
		files   []file
		entry   string
		ts      bool
		problem string
	}{
		{name: "modular", files: []file{{name: "./schema/main.sql", body: "\\i tables/\n"}, {name: "schema/tables/a.sql", body: "CREATE TABLE a (id int);"}, {name: "timescale.sql", body: "SELECT 1;"}}, entry: "schema/main.sql", ts: true},
		{name: "single file", files: []file{{name: "schema.sql", body: "CREATE TABLE a (id int);"}}, entry: "schema.sql"},
		{name: "modular wins", files: []file{{name: "schema.sql"}, {name: "schema/main.sql"}}, entry: "schema/main.sql"},
		{name: "no schema", files: []file{{name: "timescale.sql"}}, problem: "no schema"},
		{name: "escape", files: []file{{name: "../x.sql"}}, problem: "leaves the bundle"},
		{name: "absolute", files: []file{{name: "/etc/x.sql"}}, problem: "leaves the bundle"},
		{name: "symlink", files: []file{{name: "schema.sql", typ: tar.TypeSymlink}}, problem: "only regular files"},
		{name: "dotenv", files: []file{{name: ".env", body: "PGHOST=evil"}, {name: "schema.sql"}}, problem: ".env is not allowed"},
		{name: "include escapes", files: []file{{name: "schema/main.sql", body: "\\i ../../../etc/passwd\n"}}, problem: "without \"..\""},
		{name: "include absolute", files: []file{{name: "schema/main.sql", body: "\\i /etc/passwd\n"}}, problem: "without \"..\""},
		{name: "include relative", files: []file{{name: "schema/main.sql", body: "\\ir tables/a.sql\n"}}, problem: `\ir is not supported`},
		{name: "include in timescale", files: []file{{name: "schema.sql"}, {name: "timescale.sql", body: "\\i x.sql\n"}}, problem: "can't use \\i"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, err := Extract(tgz(t, c.files...), t.TempDir(), 1<<20)
			if c.problem != "" {
				var be *Error
				if !errors.As(err, &be) || !strings.Contains(be.Error(), c.problem) {
					t.Fatalf("want problem %q, got %v", c.problem, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if b.Entry != c.entry || b.Timescale != c.ts {
				t.Fatalf("got entry %q timescale %v", b.Entry, b.Timescale)
			}
		})
	}
}

func TestExtractLimits(t *testing.T) {
	big := file{name: "schema.sql", body: strings.Repeat("x", 2048)}
	if _, err := Extract(tgz(t, big), t.TempDir(), 1024); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("want size error, got %v", err)
	}
	if _, err := Extract([]byte("not gzip"), t.TempDir(), 1024); err == nil {
		t.Fatal("want error for non-gzip bundle")
	}
}
