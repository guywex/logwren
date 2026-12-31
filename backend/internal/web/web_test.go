package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestHandler(t *testing.T) {
	h := SecurityHeaders(handler(fstest.MapFS{
		"index.html":       {Data: []byte("<!doctype html>")},
		"assets/app-1a.js": {Data: []byte("1")},
	}))
	for _, tc := range []struct {
		path, cache string
		status      int
	}{
		{"/", "no-cache", 200},
		{"/assets/app-1a.js", "immutable", 200},
		{"/assets/old.js", "", 404}, // must not be cached
		{"/assets/", "", 404},       // must not list the files
	} {
		rec := get(h, tc.path)
		if cache := rec.Header().Get("Cache-Control"); rec.Code != tc.status || !strings.Contains(cache, tc.cache) || (tc.cache == "" && cache != "") {
			t.Errorf("%s: status %d, Cache-Control %q", tc.path, rec.Code, cache)
		}
		if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'none'") {
			t.Errorf("%s: no content security policy", tc.path)
		}
	}
}

func TestMissingDashboard(t *testing.T) {
	rec := get(handler(fstest.MapFS{".gitkeep": {}}), "/")
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "npm run build") {
		t.Errorf("status %d: %s", rec.Code, rec.Body)
	}
}
