package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func svgDataURI(svg string) string {
	return appIconPrefix + base64.StdEncoding.EncodeToString([]byte(svg))
}

func strPtr(s string) *string { return &s }

func TestValidateAppIcon(t *testing.T) {
	validSVG := svgDataURI(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><rect width="32" height="32" rx="6" fill="#2563eb"/></svg>`)
	svgWithDeclAndComment := svgDataURI(`<?xml version="1.0" encoding="UTF-8"?><!-- icon --><svg viewBox="0 0 16 16"><circle cx="8" cy="8" r="6"/></svg>`)
	svgWithInternalHref := svgDataURI(`<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink"><defs><linearGradient id="grad"/><mask id="mask"/></defs><use href="#grad"/><use xlink:href=" #mask "/></svg>`)

	// Exact 32 KiB SVG vs 32 KiB + 1 byte SVG.
	prefix := `<svg><!--`
	suffix := `--></svg>`
	exactMax := svgDataURI(prefix + strings.Repeat("a", maxAppIconBytes-len(prefix)-len(suffix)) + suffix)
	oversized := svgDataURI(prefix + strings.Repeat("a", maxAppIconBytes-len(prefix)-len(suffix)+1) + suffix)

	invalidUTF8 := appIconPrefix + base64.StdEncoding.EncodeToString([]byte{0xff, 0xfe, 0xfd})

	tests := []struct {
		name    string
		in      *string
		want    string
		wantErr bool
	}{
		{"nil resets", nil, "", false},
		{"empty string resets", strPtr(""), "", false},
		{"valid svg", strPtr(validSVG), validSVG, false},
		{"valid svg with xml decl and comment", strPtr(svgWithDeclAndComment), svgWithDeclAndComment, false},
		{"valid svg with internal hrefs", strPtr(svgWithInternalHref), svgWithInternalHref, false},
		{"exact 32 KiB", strPtr(exactMax), exactMax, false},
		{"oversized >32 KiB", strPtr(oversized), "", true},
		{"wrong prefix png", strPtr("data:image/png;base64,AAAA"), "", true},
		{"raw svg without prefix", strPtr("<svg/>"), "", true},
		{"invalid base64", strPtr(appIconPrefix + "!!!not-base64!!!"), "", true},
		{"empty base64 payload", strPtr(appIconPrefix), "", true},
		{"invalid utf8", strPtr(invalidUTF8), "", true},
		{"malformed xml", strPtr(svgDataURI(`<svg><rect></svg>`)), "", true},
		{"non-svg root", strPtr(svgDataURI(`<html><body>hi</body></html>`)), "", true},
		{"comment only no root", strPtr(svgDataURI(`<!-- just a comment -->`)), "", true},
		{"multiple roots", strPtr(svgDataURI(`<svg/><svg/>`)), "", true},
		{"text outside root", strPtr(svgDataURI(`junk<svg/>`)), "", true},
		{"script element", strPtr(svgDataURI(`<svg><script>alert(1)</script></svg>`)), "", true},
		{"SCRIPT uppercase", strPtr(svgDataURI(`<svg><SCRIPT>alert(1)</SCRIPT></svg>`)), "", true},
		{"foreignObject element", strPtr(svgDataURI(`<svg><foreignObject><div/></foreignObject></svg>`)), "", true},
		{"iframe element", strPtr(svgDataURI(`<svg><iframe/></svg>`)), "", true},
		{"object element", strPtr(svgDataURI(`<svg><object/></svg>`)), "", true},
		{"embed element", strPtr(svgDataURI(`<svg><embed/></svg>`)), "", true},
		{"applet element", strPtr(svgDataURI(`<svg><applet/></svg>`)), "", true},
		{"base element", strPtr(svgDataURI(`<svg><base href="#x"/></svg>`)), "", true},
		{"onload attribute", strPtr(svgDataURI(`<svg onload="alert(1)"/>`)), "", true},
		{"ONCLICK attribute", strPtr(svgDataURI(`<svg><rect ONCLICK="alert(1)"/></svg>`)), "", true},
		{"onmouseover attribute", strPtr(svgDataURI(`<svg><g onmouseover="x()"/></svg>`)), "", true},
		{"external https href", strPtr(svgDataURI(`<svg><image href="https://example.com/a.png"/></svg>`)), "", true},
		{"external http xlink:href", strPtr(svgDataURI(`<svg xmlns:xlink="http://www.w3.org/1999/xlink"><use xlink:href="http://example.com/a.svg#x"/></svg>`)), "", true},
		{"javascript href", strPtr(svgDataURI(`<svg><a href="javascript:alert(1)"/></svg>`)), "", true},
		{"data href", strPtr(svgDataURI(`<svg><image href="data:image/png;base64,AA=="/></svg>`)), "", true},
		{"empty href", strPtr(svgDataURI(`<svg><use href=""/></svg>`)), "", true},
		{"doctype directive", strPtr(svgDataURI(`<!DOCTYPE svg PUBLIC "-//W3C//DTD SVG 1.1//EN" "http://www.w3.org/Graphics/SVG/1.1/DTD/svg11.dtd"><svg/>`)), "", true},
		{"entity directive", strPtr(svgDataURI(`<!DOCTYPE svg [<!ENTITY xxe "boom">]><svg/>`)), "", true},
		{"xml-stylesheet proc inst", strPtr(svgDataURI(`<?xml-stylesheet type="text/xsl" href="evil.xsl"?><svg/>`)), "", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := validateAppIcon(tc.in)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tc.wantErr)
			}
			if !tc.wantErr && got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// memMetaQ is an in-memory querier for the meta table.
type memMetaQ struct {
	data map[string][]byte
}

type memMetaRow struct {
	val []byte
	ok  bool
}

func (r memMetaRow) Scan(dest ...any) error {
	if !r.ok {
		return pgx.ErrNoRows
	}
	*(dest[0].(*[]byte)) = append([]byte(nil), r.val...)
	return nil
}

func (m *memMetaQ) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	key := args[0].(string)
	if strings.HasPrefix(strings.TrimSpace(sql), "DELETE") {
		delete(m.data, key)
		return pgconn.CommandTag{}, nil
	}
	m.data[key] = append([]byte(nil), args[1].([]byte)...)
	return pgconn.CommandTag{}, nil
}

func (m *memMetaQ) Query(context.Context, string, ...any) (pgx.Rows, error) { return nil, nil }

func (m *memMetaQ) QueryRow(_ context.Context, _ string, args ...any) pgx.Row {
	v, ok := m.data[args[0].(string)]
	return memMetaRow{val: v, ok: ok}
}

func TestAppIconMetaHelpers(t *testing.T) {
	ctx := context.Background()
	q := &memMetaQ{data: map[string][]byte{}}

	got, err := getAppIcon(ctx, q)
	if err != nil || got != "" {
		t.Fatalf("initial getAppIcon = (%q, %v), want (\"\", nil)", got, err)
	}

	icon1 := svgDataURI(`<svg><circle r="5"/></svg>`)
	if err := setAppIcon(ctx, q, icon1); err != nil {
		t.Fatalf("setAppIcon(icon1): %v", err)
	}
	if got, err := getAppIcon(ctx, q); err != nil || got != icon1 {
		t.Fatalf("after set: got (%q, %v), want %q", got, err, icon1)
	}

	icon2 := svgDataURI(`<svg><rect width="10" height="10"/></svg>`)
	if err := setAppIcon(ctx, q, icon2); err != nil {
		t.Fatalf("setAppIcon(icon2): %v", err)
	}
	if got, err := getAppIcon(ctx, q); err != nil || got != icon2 {
		t.Fatalf("after overwrite: got (%q, %v), want %q", got, err, icon2)
	}

	if err := setAppIcon(ctx, q, ""); err != nil {
		t.Fatalf("setAppIcon(\"\"): %v", err)
	}
	if got, err := getAppIcon(ctx, q); err != nil || got != "" {
		t.Fatalf("after delete: got (%q, %v), want (\"\", nil)", got, err)
	}
}

func TestSetAppIconEarlyRejections(t *testing.T) {
	// Unauthenticated request through full router returns 401 before touching DB.
	a := newApp(Config{}, nil)
	db, err := pgxpool.New(context.Background(), "postgres://u@127.0.0.1:1/x")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a.pool.Store(db)

	req := httptest.NewRequest(http.MethodPut, "/api/admin/icon", strings.NewReader(`{"icon":null}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401 (%s)", rec.Code, rec.Body.String())
	}

	// Handler-level validation rejections.
	h := func(w http.ResponseWriter, r *http.Request) {
		a.handleSetAppIcon(w, r, &Session{UserID: 1, IsAdmin: true})
	}
	badSVG := svgDataURI(`<svg><script>alert(1)</script></svg>`)
	tests := []struct {
		name, ctype, body string
		want              int
	}{
		{"415 wrong content type", "text/plain", `{}`, http.StatusUnsupportedMediaType},
		{"400 malformed json", "application/json", `{`, http.StatusBadRequest},
		{"400 non-svg prefix", "application/json", `{"icon":"data:image/png;base64,AA=="}`, http.StatusBadRequest},
		{"400 script svg", "application/json", `{"icon":"` + badSVG + `"}`, http.StatusBadRequest},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPut, "/api/admin/icon", strings.NewReader(tc.body))
			r.Header.Set("Content-Type", tc.ctype)
			w := httptest.NewRecorder()
			h(w, r)
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tc.want, w.Body.String())
			}
		})
	}
}

// TestAppIconIntegration exercises PUT /api/admin/icon and GET /api/state
// end-to-end against a real Postgres instance when TEST_DATABASE_URL is set.
func TestAppIconIntegration(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL to run Postgres integration tests")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect db: %v", err)
	}
	defer pool.Close()

	if err := migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// Reset tables for a clean test run.
	if _, err := pool.Exec(ctx, `TRUNCATE meta, users, sessions, folders, passwords, password_shares RESTART IDENTITY CASCADE`); err != nil {
		t.Fatalf("truncate: %v", err)
	}

	app := newApp(Config{SessionMaxAge: time.Hour}, pool)
	h := app.routes()

	doJSON := func(method, path, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	findSessionCookie := func(w *httptest.ResponseRecorder) *http.Cookie {
		t.Helper()
		for _, c := range w.Result().Cookies() {
			if c.Name == sessionCookie {
				return c
			}
		}
		t.Fatalf("no %s cookie in response", sessionCookie)
		return nil
	}

	readState := func(cookie *http.Cookie) map[string]any {
		t.Helper()
		w := doJSON(http.MethodGet, "/api/state", "", cookie)
		if w.Code != http.StatusOK {
			t.Fatalf("GET /api/state = %d: %s", w.Code, w.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode state: %v", err)
		}
		return out
	}

	// 1. Before setup: /api/state returns setupRequired=true and appIcon=null.
	st := readState(nil)
	if st["setupRequired"] != true {
		t.Fatalf("before setup: setupRequired = %v, want true", st["setupRequired"])
	}
	if v, exists := st["appIcon"]; !exists || v != nil {
		t.Fatalf("before setup: appIcon = %#v (exists=%v), want nil", v, exists)
	}

	// 2. Setup admin account and register a non-admin user.
	wSetup := doJSON(http.MethodPost, "/api/setup", `{"password":"adminpassword","confirm":"adminpassword"}`, nil)
	if wSetup.Code != http.StatusOK {
		t.Fatalf("POST /api/setup = %d: %s", wSetup.Code, wSetup.Body.String())
	}
	adminCookie := findSessionCookie(wSetup)

	wReg := doJSON(http.MethodPost, "/api/register", `{"username":"alice","password":"alicepassword","confirm":"alicepassword"}`, nil)
	if wReg.Code != http.StatusOK {
		t.Fatalf("POST /api/register = %d: %s", wReg.Code, wReg.Body.String())
	}
	userCookie := findSessionCookie(wReg)

	validIcon1 := svgDataURI(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><rect width="32" height="32" fill="#2563eb"/></svg>`)
	validIcon2 := svgDataURI(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><circle cx="16" cy="16" r="14" fill="#16a34a"/></svg>`)
	badIcon := svgDataURI(`<svg onload="alert(1)"/>`)

	// 3. Unauthenticated -> 401.
	if w := doJSON(http.MethodPut, "/api/admin/icon", `{"icon":"`+validIcon1+`"}`, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauth PUT /api/admin/icon = %d, want 401", w.Code)
	}

	// 4. Non-admin -> 403.
	if w := doJSON(http.MethodPut, "/api/admin/icon", `{"icon":"`+validIcon1+`"}`, userCookie); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin PUT /api/admin/icon = %d, want 403 (%s)", w.Code, w.Body.String())
	}

	// 5. Admin with bad SVG -> 400.
	if w := doJSON(http.MethodPut, "/api/admin/icon", `{"icon":"`+badIcon+`"}`, adminCookie); w.Code != http.StatusBadRequest {
		t.Fatalf("bad svg PUT /api/admin/icon = %d, want 400 (%s)", w.Code, w.Body.String())
	}

	// 6. Admin sets valid SVG -> 200 and visible in public + authenticated /api/state.
	wSet := doJSON(http.MethodPut, "/api/admin/icon", `{"icon":"`+validIcon1+`"}`, adminCookie)
	if wSet.Code != http.StatusOK {
		t.Fatalf("admin set PUT /api/admin/icon = %d: %s", wSet.Code, wSet.Body.String())
	}
	var setResp map[string]any
	if err := json.Unmarshal(wSet.Body.Bytes(), &setResp); err != nil {
		t.Fatalf("decode setResp: %v", err)
	}
	if setResp["icon"] != validIcon1 {
		t.Fatalf("setResp icon = %#v, want %q", setResp["icon"], validIcon1)
	}

	if got := readState(nil)["appIcon"]; got != validIcon1 {
		t.Fatalf("unauth /api/state appIcon = %#v, want %q", got, validIcon1)
	}
	if got := readState(userCookie)["appIcon"]; got != validIcon1 {
		t.Fatalf("user /api/state appIcon = %#v, want %q", got, validIcon1)
	}

	// 7. Admin overwrites with second valid SVG -> 200.
	wOverwrite := doJSON(http.MethodPut, "/api/admin/icon", `{"icon":"`+validIcon2+`"}`, adminCookie)
	if wOverwrite.Code != http.StatusOK {
		t.Fatalf("admin overwrite = %d: %s", wOverwrite.Code, wOverwrite.Body.String())
	}
	if got := readState(nil)["appIcon"]; got != validIcon2 {
		t.Fatalf("after overwrite /api/state appIcon = %#v, want %q", got, validIcon2)
	}

	// 8. Admin resets to null -> 200 {"icon":null}, /api/state returns appIcon:null.
	wResetNull := doJSON(http.MethodPut, "/api/admin/icon", `{"icon":null}`, adminCookie)
	if wResetNull.Code != http.StatusOK {
		t.Fatalf("admin reset null = %d: %s", wResetNull.Code, wResetNull.Body.String())
	}
	var resetResp map[string]any
	if err := json.Unmarshal(wResetNull.Body.Bytes(), &resetResp); err != nil {
		t.Fatalf("decode resetResp: %v", err)
	}
	if v, exists := resetResp["icon"]; !exists || v != nil {
		t.Fatalf("resetResp icon = %#v (exists=%v), want nil", v, exists)
	}
	if v, exists := readState(nil)["appIcon"]; !exists || v != nil {
		t.Fatalf("after null reset /api/state appIcon = %#v (exists=%v), want nil", v, exists)
	}

	// 9. Admin sets again and resets via empty string "" -> 200 {"icon":null}.
	if w := doJSON(http.MethodPut, "/api/admin/icon", `{"icon":"`+validIcon1+`"}`, adminCookie); w.Code != http.StatusOK {
		t.Fatalf("admin re-set = %d", w.Code)
	}
	wResetEmpty := doJSON(http.MethodPut, "/api/admin/icon", `{"icon":""}`, adminCookie)
	if wResetEmpty.Code != http.StatusOK {
		t.Fatalf("admin reset empty = %d: %s", wResetEmpty.Code, wResetEmpty.Body.String())
	}
	var resetEmptyResp map[string]any
	if err := json.Unmarshal(wResetEmpty.Body.Bytes(), &resetEmptyResp); err != nil {
		t.Fatalf("decode resetEmptyResp: %v", err)
	}
	if v, exists := resetEmptyResp["icon"]; !exists || v != nil {
		t.Fatalf("resetEmptyResp icon = %#v (exists=%v), want nil", v, exists)
	}
	if v, exists := readState(nil)["appIcon"]; !exists || v != nil {
		t.Fatalf("after empty reset /api/state appIcon = %#v (exists=%v), want nil", v, exists)
	}
}
