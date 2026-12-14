package services

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/nifty-bytes/schema-controller/internal/kube"
	"github.com/nifty-bytes/schema-controller/internal/models"
)

type fakeSecrets map[string]map[string]string

func (f fakeSecrets) Secret(_ context.Context, ns, name string) (map[string][]byte, error) {
	m, ok := f[ns+"/"+name]
	if !ok {
		return nil, kube.ErrSecretUnavailable
	}
	out := map[string][]byte{}
	for k, v := range m {
		out[k] = []byte(v)
	}
	return out, nil
}

type memStore struct {
	mu    sync.Mutex
	state map[string][]byte
	files map[string][]byte
}

func newMemStore() *memStore {
	return &memStore{state: map[string][]byte{}, files: map[string][]byte{}}
}

func (m *memStore) State(_ context.Context, app string) (*models.State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := &models.State{App: app}
	if b, ok := m.state[app]; ok {
		if err := json.Unmarshal(b, st); err != nil {
			return nil, err
		}
	}
	return st, nil
}

func (m *memStore) SaveState(_ context.Context, s *models.State) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.state[s.App] = b
	m.mu.Unlock()
	return nil
}

func (m *memStore) List(ctx context.Context) ([]*models.State, error) {
	m.mu.Lock()
	var apps []string
	for a := range m.state {
		apps = append(apps, a)
	}
	m.mu.Unlock()
	sort.Strings(apps)
	var out []*models.State
	for _, a := range apps {
		s, _ := m.State(ctx, a)
		out = append(out, s)
	}
	return out, nil
}

func (m *memStore) HistoryDir(app, stamp, tag string) string {
	return "history/" + app + "/" + stamp + "-" + tag + "/"
}

func (m *memStore) PutHistory(_ context.Context, dir, name string, body []byte, _ string) error {
	m.mu.Lock()
	m.files[dir+name] = body
	m.mu.Unlock()
	return nil
}

func (m *memStore) PutBundle(_ context.Context, app, tag string, body []byte) error {
	m.mu.Lock()
	m.files["bundles/"+app+"/"+tag+".tar.gz"] = body
	m.mu.Unlock()
	return nil
}

func (m *memStore) Bundle(_ context.Context, app, tag string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.files["bundles/"+app+"/"+tag+".tar.gz"]
	return b, ok, nil
}

func (m *memStore) has(suffix string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.files {
		if strings.HasSuffix(k, suffix) {
			return true
		}
	}
	return false
}

func tgz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		must(t, tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(files[n])), Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(files[n]))
		must(t, err)
	}
	must(t, tw.Close())
	must(t, zw.Close())
	return buf.Bytes()
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
