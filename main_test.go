package main

import (
	"archive/zip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type mockTransport func(*http.Request) (*http.Response, error)

func (m mockTransport) RoundTrip(r *http.Request) (*http.Response, error) { return m(r) }
func mock(t *testing.T, fn func(*http.Request) (int, string, http.Header)) {
	t.Helper()
	old := httpClient
	oldRate := rateBlockedUntil
	rateBlockedUntil = time.Time{}
	httpClient = &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
		code, body, h := fn(r)
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: h, ContentLength: int64(len(body))}, nil
	})}
	t.Cleanup(func() { httpClient = old; rateBlockedUntil = oldRate })
}
func TestFallback404(t *testing.T) {
	mock(t, func(r *http.Request) (int, string, http.Header) {
		switch r.URL.Path {
		case "/repos/a/b":
			return 200, `{"default_branch":"trunk"}`, nil
		case "/repos/a/b/releases/latest":
			return 404, `{}`, nil
		case "/repos/a/b/commits/trunk":
			return 200, `{"sha":"abcdef"}`, nil
		}
		t.Fatalf("unexpected path %s", r.URL.Path)
		return 500, "", nil
	})
	c, e := candidate(Project{Repo: "a/b", Mode: "auto"})
	if e != nil || c.Version != "abcdef" || !c.Strip {
		t.Fatalf("%+v %v", c, e)
	}
	if _, e = candidate(Project{Repo: "a/b", Mode: "release", Asset: "app.exe"}); e == nil {
		t.Fatal("must not replace exe with source")
	}
}
func TestRateLimit(t *testing.T) {
	n := 0
	mock(t, func(r *http.Request) (int, string, http.Header) {
		n++
		return 403, `{}`, http.Header{"Retry-After": []string{"120"}}
	})
	var v any
	if e := api("repos/a/b", &v); e == nil {
		t.Fatal("expected error")
	}
	if e := api("repos/a/b", &v); e == nil || n != 1 {
		t.Fatal("must suspend API calls")
	}
}
func TestZipAndRollback(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "app.zip")
	w, _ := os.Create(f)
	z := zip.NewWriter(w)
	q, _ := z.Create("root/file.txt")
	q.Write([]byte("new"))
	z.Close()
	w.Close()
	out := filepath.Join(dir, "out")
	os.Mkdir(out, 0755)
	if e := unpack(f, out, true); e != nil {
		t.Fatal(e)
	}
	b, _ := os.ReadFile(filepath.Join(out, "file.txt"))
	if string(b) != "new" {
		t.Fatal("bad unzip")
	}
	if _, e := safePath(out, "../evil.txt"); e == nil {
		t.Fatal("path traversal allowed")
	}
	old := filepath.Join(dir, "app")
	backup := old + ".gum-backup-test"
	os.Mkdir(old, 0755)
	os.Mkdir(backup, 0755)
	os.WriteFile(filepath.Join(backup, "old.txt"), []byte("old"), 0644)
	p := Project{Folder: old, Backup: backup, Local: "2", Previous: "1"}
	if e := rollback(&p); e != nil {
		t.Fatal(e)
	}
	if p.Local != "1" {
		t.Fatal("rollback version")
	}
	if _, e := os.Stat(filepath.Join(old, "old.txt")); e != nil {
		t.Fatal(e)
	}
}
func TestSession(t *testing.T) {
	session = "testkey"
	r := httptest.NewRequest("GET", "http://127.0.0.1:8080/", nil)
	w := httptest.NewRecorder()
	handler(w, r)
	if w.Code != 403 {
		t.Fatal("must deny missing key")
	}
	r = httptest.NewRequest("GET", "http://127.0.0.1:8080/?key=testkey", nil)
	w = httptest.NewRecorder()
	handler(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "项目更新管理") {
		t.Fatal("UI unavailable")
	}
	if !newer("v1.1.0", "1.0.0") || newer("v0.9.9", "1.0.0") || newer("v2.0.0-beta", "1.0.0") {
		t.Fatal("version comparison")
	}
}
