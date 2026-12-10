// Package webui serves DryDock's browser interface at GitHub-style paths
// (/{owner}/{repo}/issues/{n}, /{owner}/{repo}/pull/{n}, ...), so the html_url
// values the REST API returns open the matching page.
package webui

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/ianzepp/drydock/internal/store"
)

//go:embed templates/*.html static/*
var assets embed.FS

// File is a changed file and its textual patch.
type File struct {
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename"`
	Status           string `json:"status"`
	Patch            string `json:"patch"`
	Additions        int    `json:"additions"`
	Deletions        int    `json:"deletions"`
}

// Pull is the live git state of a pull request.
type Pull struct {
	HeadRef, HeadSHA, BaseRef, BaseSHA, MergeCommitSHA string
	Merged, Draft, Mergeable                           bool
	MergeableState                                     string
}

// TreeEntry is one row of a git tree listing.
type TreeEntry struct {
	Name, Type, Mode string
	Size             int64
}

// Commit summarizes the latest commit touching a path.
type Commit struct {
	SHA, Subject, Author, Date string
	Count                      int
}

// ErrDiffUnavailable reports that a pull request's diff cannot be produced,
// for example after its base branch is deleted, while the rest of the pull
// request record stays readable.
var ErrDiffUnavailable = errors.New("diff unavailable")

// Backend supplies data already subject to the API's git and log safety checks,
// and performs writes through the REST API so they emit the same events.
type Backend interface {
	Files(*http.Request, store.Repo, int64) ([]File, error)
	HeadSHA(*http.Request, store.Repo, int64) (string, error)
	Pull(*http.Request, store.Repo, int64) (Pull, error)
	Log(*http.Request, store.Repo, int64) (string, error)
	Branches(*http.Request, store.Repo) ([]string, error)
	Tree(r *http.Request, repo store.Repo, ref, dir string) ([]TreeEntry, error)
	Blob(r *http.Request, repo store.Repo, ref, file string) ([]byte, error)
	LastCommit(r *http.Request, repo store.Repo, ref, path string) (Commit, error)
	API(r *http.Request, method, path string, body any) (int, []byte)
}

type Handler struct {
	Store   *store.Store
	Backend Backend
	// Writable is set when the request carried the API token; only then may
	// forms change data.
	Writable bool
	// CSRF is the per-process token every form must echo.
	CSRF string
	// Viewer is the login UI writes are attributed to, when configured.
	Viewer string
}

// NewCSRFToken returns a random token for one server process.
func NewCSRFToken() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

// reserved first path segments belong to the REST API, never to an owner.
var reserved = map[string]bool{
	"api": true, "repos": true, "search": true, "healthz": true, "user": true, "users": true,
	"orgs": true, "organizations": true, "rate_limit": true, "graphql": true, "meta": true,
	"notifications": true, "gists": true, "markdown": true, "emojis": true, "events": true,
	"feeds": true, "app": true, "applications": true, "installation": true, "licenses": true,
	"issues": true, "zen": true, "octocat": true, "gitignore": true, "authorizations": true,
}

// IsUIPath reports whether the request targets the browser interface rather
// than the REST API or a smart-HTTP git endpoint.
func IsUIPath(r *http.Request) bool {
	segs, ok := segments(r)
	if !ok {
		return false
	}
	if len(segs) == 0 {
		return true
	}
	first := segs[0]
	if first == "ui" || first == "-" {
		return true
	}
	if reserved[first] || !store.ValidName(first) {
		return false
	}
	if len(segs) >= 2 && strings.HasSuffix(segs[1], ".git") {
		return false
	}
	return true
}

// segments splits the escaped path and unescapes each segment, so an encoded
// slash stays inside its segment.
func segments(r *http.Request) ([]string, bool) {
	raw := strings.Trim(r.URL.EscapedPath(), "/")
	if raw == "" {
		return nil, true
	}
	lower := strings.ToLower(raw)
	if strings.Contains(lower, "%00") || strings.Contains(lower, "%5c") {
		return nil, false
	}
	parts := strings.Split(raw, "/")
	for i, p := range parts {
		s, err := url.PathUnescape(p)
		if err != nil || s == "" {
			return nil, false
		}
		parts[i] = s
	}
	return parts, true
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, HEAD, POST")
		h.errorPage(w, r, http.StatusMethodNotAllowed, "Method not allowed", "")
		return
	}
	segs, ok := segments(r)
	if !ok {
		h.errorPage(w, r, http.StatusNotFound, "Not found", "")
		return
	}
	if len(segs) > 0 && segs[0] == "ui" {
		h.legacyRedirect(w, r, segs[1:])
		return
	}
	if len(segs) > 0 && segs[0] == "-" {
		h.internal(w, r, segs[1:])
		return
	}
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		if !h.Writable {
			h.errorPage(w, r, http.StatusForbidden, "Sign in to make changes", "This page is open read-only. Sign in with the DryDock API token to comment, edit, or label.")
			return
		}
		if !h.sameOrigin(r) || subtle.ConstantTimeCompare([]byte(r.PostFormValue("csrf")), []byte(h.CSRF)) != 1 || h.CSRF == "" {
			h.errorPage(w, r, http.StatusForbidden, "Request rejected", "The form was stale or came from another site. Reload the page and try again.")
			return
		}
	}
	var err error
	switch len(segs) {
	case 0:
		if !h.get(w, r) {
			return
		}
		err = h.dashboard(w, r)
	case 1:
		if !h.get(w, r) {
			return
		}
		err = h.owner(w, r, segs[0])
	default:
		err = h.repoRoutes(w, r, segs[0], segs[1], segs[2:])
	}
	if err != nil {
		h.fail(w, r, err)
	}
}

// get rejects a POST to a read-only route.
func (h Handler) get(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodPost {
		w.Header().Set("Allow", "GET, HEAD")
		h.errorPage(w, r, http.StatusMethodNotAllowed, "Method not allowed", "")
		return false
	}
	return true
}

// post rejects a GET to a write-only route.
func (h Handler) post(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		h.errorPage(w, r, http.StatusMethodNotAllowed, "Method not allowed", "")
		return false
	}
	return true
}

// sameOrigin requires browser-supplied provenance headers, when present, to
// name this host; the CSRF token covers clients that send neither.
func (h Handler) sameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			return false
		}
	}
	return true
}

func (h Handler) legacyRedirect(w http.ResponseWriter, r *http.Request, rest []string) {
	target := ""
	switch {
	case len(rest) == 0:
		target = "/"
	case len(rest) >= 3 && store.ValidName(rest[0]) && store.ValidName(rest[1]):
		base := "/" + url.PathEscape(rest[0]) + "/" + url.PathEscape(rest[1])
		switch {
		case rest[2] == "issues" && len(rest) <= 4:
			target = base + "/issues"
			if len(rest) == 4 {
				target += "/" + url.PathEscape(rest[3])
			}
		case rest[2] == "pulls" && len(rest) == 3:
			target = base + "/pulls"
		case rest[2] == "pulls" && len(rest) == 4:
			target = base + "/pull/" + url.PathEscape(rest[3])
		case rest[2] == "runs" && len(rest) == 3:
			target = base + "/actions"
		case rest[2] == "runs" && len(rest) == 4:
			target = base + "/actions/runs/" + url.PathEscape(rest[3])
		}
	}
	if target == "" {
		h.errorPage(w, r, http.StatusNotFound, "Not found", "")
		return
	}
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, target, http.StatusMovedPermanently)
}

func (h Handler) internal(w http.ResponseWriter, r *http.Request, rest []string) {
	if len(rest) == 1 && rest[0] == "login" {
		back := safeReturn(r.URL.Query().Get("return"))
		if h.Writable {
			http.Redirect(w, r, back, http.StatusSeeOther)
			return
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="DryDock"`)
		h.errorPage(w, r, http.StatusUnauthorized, "Sign in", "Enter any username and the DryDock API token as the password.")
		return
	}
	if len(rest) == 2 && rest[0] == "static" {
		if !h.get(w, r) {
			return
		}
		b, err := fs.ReadFile(assets, "static/"+rest[1])
		if err != nil || strings.Contains(rest[1], "/") {
			h.errorPage(w, r, http.StatusNotFound, "Not found", "")
			return
		}
		switch {
		case strings.HasSuffix(rest[1], ".css"):
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
		case strings.HasSuffix(rest[1], ".svg"):
			w.Header().Set("Content-Type", "image/svg+xml")
		default:
			w.Header().Set("Content-Type", "application/octet-stream")
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "public, max-age=300")
		_, _ = w.Write(b)
		return
	}
	h.errorPage(w, r, http.StatusNotFound, "Not found", "")
}

func (h Handler) repoRoutes(w http.ResponseWriter, r *http.Request, owner, name string, rest []string) error {
	if !store.ValidName(owner) || !store.ValidName(name) {
		return sql.ErrNoRows
	}
	repo, err := h.Store.Repo(r.Context(), owner, name)
	if err != nil {
		return err
	}
	c, err := h.repoContext(r, repo)
	if err != nil {
		return err
	}
	num := func(s string) (int64, bool) {
		n, err := strconv.ParseInt(s, 10, 64)
		return n, err == nil && n > 0
	}
	n := len(rest)
	if n == 0 {
		if !h.get(w, r) {
			return nil
		}
		return h.code(w, r, c, "tree", nil)
	}
	switch rest[0] {
	case "tree", "blob":
		if !h.get(w, r) {
			return nil
		}
		return h.code(w, r, c, rest[0], rest[1:])
	case "issues":
		switch {
		case n == 1:
			if h.get(w, r) {
				return h.issueList(w, r, c)
			}
			return nil
		case n == 2 && rest[1] == "new":
			if r.Method == http.MethodPost {
				return h.createIssue(w, r, c)
			}
			return h.newIssue(w, r, c)
		case n == 4 && rest[1] == "comments":
			id, ok := num(rest[2])
			if !ok || !h.post(w, r) {
				return notFoundUnless(ok)
			}
			return h.commentAction(w, r, c, id, rest[3])
		}
		id, ok := num(rest[1])
		if !ok {
			return sql.ErrNoRows
		}
		if n == 2 {
			if h.get(w, r) {
				return h.issuePage(w, r, c, id)
			}
			return nil
		}
		if n == 3 && h.post(w, r) {
			return h.threadAction(w, r, c, "issues", id, rest[2])
		}
		return notFoundUnless(n == 3)
	case "pulls":
		if n == 1 {
			if h.get(w, r) {
				return h.pullList(w, r, c)
			}
			return nil
		}
		if id, ok := num(rest[1]); ok && n == 2 {
			http.Redirect(w, r, c.Base+"/pull/"+strconv.FormatInt(id, 10), http.StatusMovedPermanently)
			return nil
		}
		return sql.ErrNoRows
	case "pull":
		if n < 2 {
			return sql.ErrNoRows
		}
		id, ok := num(rest[1])
		if !ok {
			return sql.ErrNoRows
		}
		if n == 2 || (n == 3 && (rest[2] == "files" || rest[2] == "checks")) {
			if !h.get(w, r) {
				return nil
			}
			tab := "conversation"
			if n == 3 {
				tab = rest[2]
			}
			return h.pullPage(w, r, c, id, tab)
		}
		if n == 3 && h.post(w, r) {
			return h.threadAction(w, r, c, "pull", id, rest[2])
		}
		return notFoundUnless(n == 3)
	case "actions":
		if !h.get(w, r) {
			return nil
		}
		if n == 1 {
			return h.runList(w, r, c)
		}
		if n == 3 && rest[1] == "runs" {
			if id, ok := num(rest[2]); ok {
				return h.runPage(w, r, c, id)
			}
		}
		return sql.ErrNoRows
	case "labels":
		if n == 1 {
			if h.get(w, r) {
				return h.labelPage(w, r, c)
			}
			return nil
		}
		if n == 2 && h.post(w, r) {
			return h.labelAction(w, r, c, rest[1])
		}
		return notFoundUnless(n == 2)
	}
	return sql.ErrNoRows
}

// notFoundUnless returns nil once a method error was already written.
func notFoundUnless(handled bool) error {
	if handled {
		return nil
	}
	return sql.ErrNoRows
}

var errInvalidState = errors.New("invalid state")

// apiError carries a failed in-process API write back to the user.
type apiError struct {
	status  int
	message string
}

func (e apiError) Error() string { return e.message }

func (h Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	var ae apiError
	switch {
	case errors.As(err, &ae):
		title := "Could not save the change"
		if ae.status == http.StatusNotFound {
			title = "Not found"
		}
		h.errorPage(w, r, ae.status, title, ae.message)
	case errors.Is(err, errInvalidState):
		h.errorPage(w, r, http.StatusBadRequest, "Invalid state", "Use open, closed, or all.")
	case errors.Is(err, sql.ErrNoRows):
		h.errorPage(w, r, http.StatusNotFound, "Not found", "")
	default:
		h.errorPage(w, r, http.StatusInternalServerError, "Internal server error", "")
	}
}

type errorData struct{ Message, Detail string }

func (h Handler) errorPage(w http.ResponseWriter, r *http.Request, status int, msg, detail string) {
	h.renderStatus(w, r, status, "error", layout{Title: msg, Data: errorData{msg, detail}})
}

// layout is the data every page template receives.
type layout struct {
	Title    string
	Repo     *repoContext
	Tab      string
	CSRF     string
	Writable bool
	Return   string
	Data     any
}

func (h Handler) render(w http.ResponseWriter, r *http.Request, page string, l layout) error {
	h.renderStatus(w, r, http.StatusOK, page, l)
	return nil
}

func (h Handler) renderStatus(w http.ResponseWriter, r *http.Request, status int, page string, l layout) {
	l.CSRF = h.CSRF
	l.Writable = h.Writable
	l.Return = r.URL.RequestURI()
	t, ok := pages[page]
	var b bytes.Buffer
	err := errors.New("unknown page")
	if ok {
		err = t.ExecuteTemplate(&b, "layout", l)
	}
	if err != nil {
		log.Printf("webui: render %s: %v", page, err)
		status = http.StatusInternalServerError
		b.Reset()
		b.WriteString("Internal server error\n")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	} else {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https:; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(b.Bytes())
	}
}

var pages = map[string]*template.Template{}

func init() {
	names, err := fs.Glob(assets, "templates/*.html")
	if err != nil {
		panic(err)
	}
	for _, name := range names {
		page := strings.TrimSuffix(strings.TrimPrefix(name, "templates/"), ".html")
		if page == "layout" || page == "partials" {
			continue
		}
		pages[page] = template.Must(template.New("layout").Funcs(funcs).ParseFS(assets, "templates/layout.html", "templates/partials.html", name))
	}
}

// redirect answers a successful form post.
func redirect(w http.ResponseWriter, r *http.Request, target string) error {
	http.Redirect(w, r, target, http.StatusSeeOther)
	return nil
}

// safeReturn keeps a post-login redirect on this site. Browsers drop tabs and
// newlines and treat a backslash as a slash, so any of those could turn a
// local path into //other.host.
func safeReturn(back string) string {
	if !strings.HasPrefix(back, "/") || strings.HasPrefix(back, "//") || strings.ContainsAny(back, "\\") {
		return "/"
	}
	for _, r := range back {
		if r < ' ' || r == 0x7f {
			return "/"
		}
	}
	return back
}
