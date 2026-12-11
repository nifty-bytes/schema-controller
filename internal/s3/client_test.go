package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClient(t *testing.T) {
	objects := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=ak/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		key, ok := strings.CutPrefix(r.URL.Path, "/bucket/")
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch {
		case r.Method == http.MethodGet && key == "":
			// two pages: first returns one key and a token
			if r.URL.Query().Get("continuation-token") == "" {
				fmt.Fprint(w, `<ListBucketResult><Contents><Key>apps/a.yaml</Key></Contents><IsTruncated>true</IsTruncated><NextContinuationToken>t1</NextContinuationToken></ListBucketResult>`)
				return
			}
			fmt.Fprint(w, `<ListBucketResult><Contents><Key>apps/b.yaml</Key></Contents><IsTruncated>false</IsTruncated></ListBucketResult>`)
		case r.Method == http.MethodGet:
			v, ok := objects[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `<Error><Code>NoSuchKey</Code></Error>`)
				return
			}
			fmt.Fprint(w, v)
		case r.Method == http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			objects[key] = string(b)
		case r.Method == http.MethodDelete:
			delete(objects, key)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL, "us-east-1", "bucket", "ak", "sk", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := c.Put(ctx, "apps/a.yaml", []byte("name: a"), "application/yaml"); err != nil {
		t.Fatal(err)
	}
	if b, err := c.Get(ctx, "apps/a.yaml"); err != nil || string(b) != "name: a" {
		t.Fatalf("Get = %q, %v", b, err)
	}
	if err := c.Delete(ctx, "apps/a.yaml"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, "apps/a.yaml"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after delete: %v", err)
	}
	keys, err := c.List(ctx, "apps/")
	if err != nil || strings.Join(keys, ",") != "apps/a.yaml,apps/b.yaml" {
		t.Fatalf("List = %v, %v", keys, err)
	}
}
