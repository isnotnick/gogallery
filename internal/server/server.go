// Package server is the HTTP front end.
package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/isnotnick/gogallery/internal/config"
	"github.com/isnotnick/gogallery/internal/media"
	"github.com/isnotnick/gogallery/internal/store"
	"github.com/isnotnick/gogallery/web"
)

const pageSize = 120

// Server serves the gallery.
type Server struct {
	cfg      config.Config
	store    *store.Store
	lib      *media.Library
	version  string
	pages    map[string]*template.Template
	sessions sessionCache
	loginMu  sync.Mutex
}

// New builds the server and parses its templates.
func New(cfg config.Config, st *store.Store, lib *media.Library, version string) (*Server, error) {
	s := &Server{cfg: cfg, store: st, lib: lib, version: version, pages: map[string]*template.Template{},
		sessions: sessionCache{m: map[string]time.Time{}}}
	funcs := template.FuncMap{
		"dirURL":   dirURL,
		"duration": fmtDuration,
		"size":     fmtSize,
		"date":     func(t time.Time) string { return t.Format("2 Jan 2006 15:04") },
		"thumbURL": func(id, mtime int64) string { return fmt.Sprintf("/thumb/%d?v=%d", id, mtime) },
		"add":      func(a, b int) int { return a + b },
	}
	for _, name := range []string{"login", "browse", "image", "video"} {
		t, err := template.New("").Funcs(funcs).ParseFS(web.Files, "templates/layout.html", "templates/partials.html", "templates/"+name+".html")
		if err != nil {
			return nil, err
		}
		s.pages[name] = t
	}
	return s, nil
}

// Handler returns the HTTP routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(web.Files, "static")
	fileServer := http.FileServer(http.FS(static))
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=86400")
		fileServer.ServeHTTP(w, r)
	})))
	mux.HandleFunc("GET /login", s.handleLoginForm)
	mux.HandleFunc("POST /login", s.handleLogin)
	mux.HandleFunc("POST /logout", s.handleLogout)

	auth := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, s.requireAuth(h)) }
	auth("GET /{$}", s.handleBrowse)
	auth("GET /browse/{dir...}", s.handleBrowse)
	auth("GET /search", s.handleSearch)
	auth("GET /view/{id}", s.handleView)
	auth("GET /file/{id}", s.handleFile)
	auth("GET /stream/{id}", s.handleStream)
	auth("GET /thumb/{id}", s.handleThumb)
	auth("GET /preview/{id}/{idx}", s.handlePreview)
	auth("POST /rescan", s.handleRescan)
	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; media-src 'self' blob:; "+
			"style-src 'self'; script-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
		next.ServeHTTP(w, r)
	})
}

// basePage carries what every page's layout needs.
type basePage struct {
	Site    string
	Title   string
	Version string
	Authed  bool
	Status  media.Status
	Query   string
	Path    string // current URL, to come back to after an action
}

func (s *Server) base(r *http.Request, title string) basePage {
	b := basePage{Site: s.cfg.Title, Title: title, Version: s.version, Path: r.URL.RequestURI()}
	if s.authenticated(r) {
		b.Authed = true
		b.Status = s.lib.Status(r.Context())
	}
	return b
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, data any) {
	var buf bytes.Buffer
	if err := s.pages[name].ExecuteTemplate(&buf, "layout", data); err != nil {
		s.serverError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	buf.WriteTo(w)
}

func (s *Server) serverError(w http.ResponseWriter, err error) {
	log.Printf("error: %v", err)
	http.Error(w, "internal server error", http.StatusInternalServerError)
}

// dirURL builds the browse URL for a folder, escaping each path segment.
func dirURL(dir string) string {
	if dir == "" {
		return "/"
	}
	parts := strings.Split(dir, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return "/browse/" + strings.Join(parts, "/")
}

func fmtDuration(sec float64) string {
	if sec <= 0 || math.IsNaN(sec) {
		return ""
	}
	t := int(sec + 0.5)
	h, m, s := t/3600, (t/60)%60, t%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

func fmtSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

type crumb struct {
	Name string
	URL  string
}

func crumbs(dir string) []crumb {
	out := []crumb{{Name: "Home", URL: "/"}}
	if dir == "" {
		return out
	}
	var acc []string
	for _, p := range strings.Split(dir, "/") {
		acc = append(acc, p)
		out = append(out, crumb{Name: p, URL: dirURL(strings.Join(acc, "/"))})
	}
	return out
}

// listParams are the filter/sort/page settings shared by listings and the viewer.
type listParams struct {
	Kind string
	Sort string
	Page int
}

func parseListParams(r *http.Request) listParams {
	q := r.URL.Query()
	p := listParams{Kind: q.Get("kind"), Sort: q.Get("sort")}
	if p.Kind != store.KindImage && p.Kind != store.KindVideo {
		p.Kind = ""
	}
	switch p.Sort {
	case "newest", "oldest", "largest":
	default:
		p.Sort = ""
	}
	p.Page, _ = strconv.Atoi(q.Get("page"))
	if p.Page < 1 {
		p.Page = 1
	}
	return p
}

// encode returns the query string (with leading '?' if non-empty) for these settings.
func (p listParams) encode(extra url.Values) string {
	v := url.Values{}
	if p.Kind != "" {
		v.Set("kind", p.Kind)
	}
	if p.Sort != "" {
		v.Set("sort", p.Sort)
	}
	if p.Page > 1 {
		v.Set("page", strconv.Itoa(p.Page))
	}
	for k, vals := range extra {
		v[k] = vals
	}
	if len(v) == 0 {
		return ""
	}
	return "?" + v.Encode()
}

type browsePage struct {
	basePage
	Dir      string
	Crumbs   []crumb
	Dirs     []store.Dir
	Items    []store.Media
	Total    int
	Pages    int
	Params   listParams
	IsSearch bool
	base     string // path the listing lives at
}

// Link returns this listing's URL with the given filter, sort and page.
func (p *browsePage) Link(kind, sort string, page int) string {
	lp := listParams{Kind: kind, Sort: sort, Page: page}
	var extra url.Values
	if p.IsSearch {
		extra = url.Values{"q": {p.Query}}
	}
	return p.base + lp.encode(extra)
}

// ViewURL links to an item, keeping the current filter and sort for prev/next.
func (p *browsePage) ViewURL(id int64) string {
	return fmt.Sprintf("/view/%d", id) + listParams{Kind: p.Params.Kind, Sort: p.Params.Sort}.encode(nil)
}

func (s *Server) handleBrowse(w http.ResponseWriter, r *http.Request) {
	dir := strings.Trim(r.PathValue("dir"), "/")
	if dir != "" && (path.Clean(dir) != dir || !s.store.DirExists(r.Context(), dir)) {
		http.NotFound(w, r)
		return
	}
	p := parseListParams(r)
	ctx := r.Context()
	dirs, err := s.store.SubDirs(ctx, dir)
	if err != nil {
		s.serverError(w, err)
		return
	}
	items, total, err := s.store.ListDir(ctx, dir, store.ListOptions{
		Kind: p.Kind, Sort: p.Sort, Limit: pageSize, Offset: (p.Page - 1) * pageSize})
	if err != nil {
		s.serverError(w, err)
		return
	}
	title := path.Base(dir)
	if dir == "" {
		title = "Home"
	}
	s.render(w, r, "browse", &browsePage{
		basePage: s.base(r, title), Dir: dir, Crumbs: crumbs(dir), Dirs: dirs, Items: items, Total: total,
		Pages: (total + pageSize - 1) / pageSize, Params: p, base: dirURL(dir),
	})
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	p := parseListParams(r)
	items, total, err := s.store.Search(r.Context(), q, store.ListOptions{
		Kind: p.Kind, Sort: p.Sort, Limit: pageSize, Offset: (p.Page - 1) * pageSize})
	if err != nil {
		s.serverError(w, err)
		return
	}
	bp := s.base(r, "Search")
	bp.Query = q
	s.render(w, r, "browse", &browsePage{
		basePage: bp, Crumbs: []crumb{{Name: "Home", URL: "/"}, {Name: "Search: " + q}},
		Items: items, Total: total, Pages: (total + pageSize - 1) / pageSize, Params: p, IsSearch: true, base: "/search",
	})
}

func (s *Server) mediaFromPath(w http.ResponseWriter, r *http.Request) (store.Media, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return store.Media{}, false
	}
	m, err := s.store.Get(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return m, false
	}
	if err != nil {
		s.serverError(w, err)
		return m, false
	}
	return m, true
}

type viewPage struct {
	basePage
	M        store.Media
	Crumbs   []crumb
	Prev     string
	Next     string
	Back     string
	Pos      int
	Total    int
	Mode     string
	Frames   int
	CanTrans bool
}

func (s *Server) handleView(w http.ResponseWriter, r *http.Request) {
	m, ok := s.mediaFromPath(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if m.IsVideo() && !m.Probed && s.lib.HasFFmpeg() {
		if pm, err := s.lib.EnsureProbed(ctx, m); err == nil {
			m = pm
		}
	}
	p := parseListParams(r)
	prev, next, pos, total, err := s.store.Neighbours(ctx, m, store.ListOptions{Kind: p.Kind, Sort: p.Sort})
	if err != nil {
		s.serverError(w, err)
		return
	}
	qs := listParams{Kind: p.Kind, Sort: p.Sort}.encode(nil)
	vp := &viewPage{basePage: s.base(r, m.Name), M: m, Crumbs: append(crumbs(m.Dir), crumb{Name: m.Name}),
		Pos: pos, Total: total, Back: dirURL(m.Dir) + qs}
	if prev != 0 {
		vp.Prev = fmt.Sprintf("/view/%d%s", prev, qs)
	}
	if next != 0 {
		vp.Next = fmt.Sprintf("/view/%d%s", next, qs)
	}
	if !m.IsVideo() {
		s.render(w, r, "image", vp)
		return
	}
	vp.Mode = s.lib.PlayMode(m)
	vp.CanTrans = s.lib.HasFFmpeg()
	vp.Frames = s.lib.PreviewCount(m)
	if vp.Frames > 0 {
		s.lib.WarmPreviews(m.ID)
	}
	s.render(w, r, "video", vp)
}

func contentType(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mp4", ".m4v", ".mov":
		return "video/mp4" // QuickTime files are ISO-BMFF; browsers play them when labelled MP4
	case ".webm":
		return "video/webm"
	case ".mkv":
		return "video/x-matroska"
	case ".ogv":
		return "video/ogg"
	case ".avif":
		return "image/avif"
	case ".webp":
		return "image/webp"
	}
	if t := mime.TypeByExtension(filepath.Ext(name)); t != "" {
		return t
	}
	return "application/octet-stream"
}

func (s *Server) handleFile(w http.ResponseWriter, r *http.Request) {
	m, ok := s.mediaFromPath(w, r)
	if !ok {
		return
	}
	f, err := os.Open(s.lib.FilePath(m))
	if err != nil {
		http.Error(w, "file is no longer available", http.StatusNotFound)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		s.serverError(w, err)
		return
	}
	disp := "inline"
	if r.URL.Query().Get("download") != "" {
		disp = "attachment"
	}
	w.Header().Set("Content-Type", contentType(m.Name))
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disp, map[string]string{"filename": m.Name}))
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeContent(w, r, m.Name, st.ModTime(), f)
}

// flushWriter pushes each chunk of a live stream to the client immediately.
type flushWriter struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if err == nil {
		err = f.rc.Flush()
	}
	return n, err
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	m, ok := s.mediaFromPath(w, r)
	if !ok {
		return
	}
	ff := s.lib.FFmpeg()
	if ff == nil || !m.IsVideo() {
		http.NotFound(w, r)
		return
	}
	if !m.Probed {
		var err error
		if m, err = s.lib.EnsureProbed(r.Context(), m); err != nil {
			s.serverError(w, err)
			return
		}
	}
	start, _ := strconv.ParseFloat(r.URL.Query().Get("start"), 64)
	if start < 0 || math.IsNaN(start) || math.IsInf(start, 0) || (m.Duration > 0 && start >= m.Duration) {
		start = 0
	}
	file := s.lib.FilePath(m)
	if start > 0 && ff.CopiesVideo(m) {
		kctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		if k, err := ff.KeyframeBefore(kctx, file, start); err == nil {
			start = k
		}
		cancel()
	}
	// Tells the player where the stream really starts (see player.js).
	w.Header().Set("X-Stream-Start", strconv.FormatFloat(start, 'f', 3, 64))
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	if r.Method == http.MethodHead {
		return
	}
	rc := http.NewResponseController(w)
	rc.SetWriteDeadline(time.Time{})
	if err := ff.Transcode(r.Context(), file, m, start, flushWriter{w, rc}); err != nil {
		log.Printf("stream %s: %v", m.Path, err)
	}
}

func (s *Server) handleThumb(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := s.lib.Thumbnail(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		kind := store.KindImage
		if m, gerr := s.store.Get(r.Context(), id); gerr == nil {
			kind = m.Kind
		}
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(placeholder(kind))
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=604800")
	w.Write(b)
}

func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	m, ok := s.mediaFromPath(w, r)
	if !ok {
		return
	}
	idx, err := strconv.Atoi(r.PathValue("idx"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := s.lib.Preview(r.Context(), m, idx)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("preview %s #%d: %v", m.Path, idx, err)
		http.Error(w, "preview unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Write(b)
}

func (s *Server) handleRescan(w http.ResponseWriter, r *http.Request) {
	s.lib.Rescan()
	http.Redirect(w, r, safeNext(r.FormValue("next")), http.StatusSeeOther)
}

func placeholder(kind string) []byte {
	icon := `<path d="M120 105h160v110H120z" fill="none" stroke="#5b6270" stroke-width="10" stroke-linejoin="round"/>` +
		`<circle cx="160" cy="140" r="12" fill="#5b6270"/><path d="M130 205l45-45 30 30 25-25 40 40" fill="none" stroke="#5b6270" stroke-width="10" stroke-linejoin="round"/>`
	if kind == store.KindVideo {
		icon = `<circle cx="200" cy="160" r="60" fill="none" stroke="#5b6270" stroke-width="10"/><path d="M185 132v56l46-28z" fill="#5b6270"/>`
	}
	return []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 400 320"><rect width="400" height="320" fill="#22262e"/>` + icon + `</svg>`)
}
