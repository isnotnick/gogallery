package server

import (
	"context"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/isnotnick/gogallery/internal/config"
	"github.com/isnotnick/gogallery/internal/media"
	"github.com/isnotnick/gogallery/internal/store"
)

func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(newTestHandler(t))
	t.Cleanup(ts.Close)
	return ts
}

func newTestHandler(t *testing.T) http.Handler {
	t.Helper()
	dir := t.TempDir()
	mediaDir := filepath.Join(dir, "media")
	os.MkdirAll(filepath.Join(mediaDir, "Album"), 0o755)
	f, err := os.Create(filepath.Join(mediaDir, "Album", "pic.png"))
	if err != nil {
		t.Fatal(err)
	}
	png.Encode(f, image.NewRGBA(image.Rect(0, 0, 32, 24)))
	f.Close()

	cfg := config.Default()
	cfg.MediaDir = mediaDir
	cfg.Password = "hunter2"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	lib, err := media.New(ctx, cfg, st, nil) // no ffmpeg
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, st, lib, "test")
	if err != nil {
		t.Fatal(err)
	}
	return srv.Handler()
}

func TestLoginFlow(t *testing.T) {
	ts := newTestServer(t)
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// Not logged in: pages redirect to login, other requests get 401.
	req, _ := http.NewRequest("GET", ts.URL+"/browse/Album", nil)
	req.Header.Set("Accept", "text/html")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), "/login?next=") {
		t.Fatalf("unauthenticated page: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp, _ = c.Get(ts.URL + "/thumb/1")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated thumb: %d", resp.StatusCode)
	}

	// Wrong password.
	resp, _ = c.PostForm(ts.URL+"/login", url.Values{"password": {"nope"}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad password: %d", resp.StatusCode)
	}

	// Right password, with an off-site next URL that must be ignored.
	resp, _ = c.PostForm(ts.URL+"/login", url.Values{"password": {"hunter2"}, "next": {"//evil.example/"}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Fatalf("login: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}

	resp, _ = c.Get(ts.URL + "/browse/Album")
	body := readAll(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, "pic.png") {
		t.Fatalf("album page: %d", resp.StatusCode)
	}
	resp, _ = c.Get(ts.URL + "/thumb/1")
	readAll(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/jpeg" {
		t.Fatalf("thumb: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	req, _ = http.NewRequest("GET", ts.URL+"/file/1", nil)
	req.Header.Set("Range", "bytes=0-3")
	resp, _ = c.Do(req)
	if b := readAll(t, resp); resp.StatusCode != http.StatusPartialContent || b != "\x89PNG" {
		t.Fatalf("file range: %d %q", resp.StatusCode, b)
	}
	resp, _ = c.Get(ts.URL + "/browse/..%2F..")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("path traversal: %d", resp.StatusCode)
	}

	// Logout ends the session.
	resp, _ = c.PostForm(ts.URL+"/logout", nil)
	resp.Body.Close()
	resp, _ = c.Get(ts.URL + "/thumb/1")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("after logout: %d", resp.StatusCode)
	}
}

func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSecureCookieOverHTTPS(t *testing.T) {
	for _, tls := range []bool{false, true} {
		ts := httptest.NewUnstartedServer(newTestHandler(t))
		if tls {
			ts.StartTLS()
		} else {
			ts.Start()
		}
		c := ts.Client()
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		resp, err := c.PostForm(ts.URL+"/login", url.Values{"password": {"hunter2"}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		cookies := resp.Cookies()
		if len(cookies) != 1 || cookies[0].Secure != tls || !cookies[0].HttpOnly {
			t.Errorf("tls=%v: cookies %+v", tls, cookies)
		}
		ts.Close()
	}
}

func TestSafeNext(t *testing.T) {
	for in, want := range map[string]string{
		"": "/", "/a?b=c": "/a?b=c", "//evil": "/", "/\\evil": "/", "http://evil": "/", "relative": "/",
	} {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDirURL(t *testing.T) {
	if got := dirURL("a b/c#d"); got != "/browse/a%20b/c%23d" {
		t.Errorf("dirURL = %q", got)
	}
}
