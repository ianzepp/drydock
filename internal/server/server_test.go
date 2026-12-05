package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ianzepp/drydock/internal/store"
)

func TestAPI(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ts := httptest.NewServer(New(db, "secret", "alice"))
	defer ts.Close()
	request := func(method, path, body, auth string, want int) map[string]any {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		res, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != want {
			t.Fatalf("%s %s: %d want %d: %s", method, path, res.StatusCode, want, b)
		}
		var result map[string]any
		if err = json.Unmarshal(b, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	request("GET", "/healthz", "", "", 200)
	request("GET", "/api/v3/healthz", "", "", 200)
	for _, auth := range []string{"", "Bearer wrong", "Basic secret", "Bearer secret extra"} {
		r := request("GET", "/repos/acme/demo", "", auth, 401)
		if r["message"] != "Requires authentication" {
			t.Fatal(r)
		}
	}
	r := request("POST", "/repos", `{"owner":"acme","name":"demo","private":true}`, "Bearer secret", 201)
	if r["full_name"] != "acme/demo" || r["private"] != true || r["default_branch"] != "main" || r["id"].(float64) < 1 {
		t.Fatal(r)
	}
	if r["owner"].(map[string]any)["login"] != "acme" {
		t.Fatal(r)
	}
	request("POST", "/repos", `{"owner":"acme","name":"demo"}`, "Bearer secret", 422)
	r = request("GET", "/api/v3/repos/acme/demo", "", "token secret", 200)
	if r["name"] != "demo" {
		t.Fatal(r)
	}
	r = request("PATCH", "/api/v3/repos/acme/demo", `{"private":false,"default_branch":"trunk","delete_branch_on_merge":true}`, "Bearer secret", 200)
	if r["private"] != false || r["default_branch"] != "trunk" || r["delete_branch_on_merge"] != true {
		t.Fatal(r)
	}
	r = request("GET", "/repos/acme/demo/collaborators/alice/permission", "", "Bearer secret", 200)
	if r["permission"] != "admin" {
		t.Fatal(r)
	}
	r = request("GET", "/api/v3/repos/acme/demo/collaborators/ALICE/permission", "", "Bearer secret", 200)
	if r["permission"] != "admin" {
		t.Fatal(r)
	}
	r = request("GET", "/repos/acme/demo/collaborators/mallory/permission", "", "Bearer secret", 200)
	if r["permission"] != "none" {
		t.Fatal(r)
	}
	request("GET", "/repos/acme/missing/collaborators/alice/permission", "", "Bearer secret", 404)
	request("PATCH", "/repos/acme/missing", `{}`, "Bearer secret", 404)
	for _, name := range []string{"..", "a..b", "-bad", "a/b", "a\\b", "a\u0000b"} {
		body, _ := json.Marshal(map[string]any{"owner": "acme", "name": name})
		request("POST", "/repos", string(body), "Bearer secret", 422)
	}
	request("GET", "/repos/acme/a%2Fb", "", "Bearer secret", 400)
	request("POST", "/repos", `{bad`, "Bearer secret", 400)
	for _, branch := range []string{"", "-x", "a/../b", "a.lock", "a b", "a\\b", "a//b"} {
		body, _ := json.Marshal(map[string]string{"default_branch": branch})
		request("PATCH", "/repos/acme/demo", string(body), "Bearer secret", 422)
	}
	request("PATCH", "/repos/acme/demo", `{"default_branch":"feature/one"}`, "Bearer secret", 200)
	for _, name := range []string{"", "..", "a/b", "a\\b", "-bad", "a\u0000b"} {
		body, _ := json.Marshal(map[string]string{"name": name})
		request("PATCH", "/repos/acme/demo", string(body), "Bearer secret", 422)
	}
	request("POST", "/repos", `{"owner":"acme","name":"taken"}`, "Bearer secret", 201)
	request("PATCH", "/repos/acme/demo", `{"name":"TAKEN","private":true}`, "Bearer secret", 422)
	r = request("GET", "/repos/acme/demo", "", "Bearer secret", 200)
	if r["private"] != false {
		t.Fatal(r)
	}
	id := r["id"]
	r = request("PATCH", "/api/v3/repos/acme/demo", `{"name":"renamed"}`, "Bearer secret", 200)
	if r["name"] != "renamed" || r["full_name"] != "acme/renamed" || r["id"] != id {
		t.Fatal(r)
	}
	request("GET", "/repos/acme/demo", "", "Bearer secret", 404)
	r = request("GET", "/repos/acme/renamed", "", "Bearer secret", 200)
	if r["id"] != id {
		t.Fatal(r)
	}
}

func TestPermissionWithoutConfiguredUser(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.CreateRepo(t.Context(), "acme", "demo", false, "main", false); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/repos/acme/demo/collaborators/alice/permission", nil)
	req.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	New(db, "secret").ServeHTTP(w, req)
	var result map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if w.Code != 200 || result["permission"] != "none" {
		t.Fatalf("%d %v", w.Code, result)
	}
}
