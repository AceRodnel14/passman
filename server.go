package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/puddle/v2"
)

//go:embed all:web/dist
var distFS embed.FS

type App struct {
	cfg     Config
	pool    atomic.Pointer[pgxpool.Pool] // set once the database is reachable; see db()
	limiter *limiter                     // failed logins, per username

	exportIP  *limiter // failed /api/export logins, per client IP
	masterIP  *limiter // failed master keys on /api/backup-all, per client IP
	masterAll *limiter // failed master keys on /api/backup-all, all clients together

	kdf    sem // concurrent logins and exports (Argon2 memory)
	kdfAll sem // concurrent backup-all runs
}

func newApp(cfg Config, db *pgxpool.Pool) *App {
	a := &App{
		cfg:       cfg,
		limiter:   newLimiter(maxFails, failWindow),
		exportIP:  newLimiter(20, 15*time.Minute),
		masterIP:  newLimiter(5, 15*time.Minute),
		masterAll: newLimiter(5, 15*time.Minute),
		kdf:       make(sem, 2),
		kdfAll:    make(sem, 1),
	}
	if db != nil {
		a.pool.Store(db)
	}
	return a
}

// db returns the connection pool. Routed /api/ requests only reach handlers
// once the pool is set (see requireDB), so it is non-nil there.
func (a *App) db() *pgxpool.Pool { return a.pool.Load() }

// requireDB answers every /api/ request with 503 JSON until the pool is set.
func (a *App) requireDB(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.pool.Load() == nil && strings.HasPrefix(r.URL.Path, "/api/") {
			writeDBNotReady(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// handleReady reports readiness: the pool is set and the database answers.
func (a *App) handleReady(w http.ResponseWriter, r *http.Request) {
	db := a.pool.Load()
	if db == nil {
		http.Error(w, "database not ready", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := db.Ping(ctx); err != nil {
		http.Error(w, "database not ready", http.StatusServiceUnavailable)
		return
	}
	w.Write([]byte("ok"))
}

type authedHandler func(http.ResponseWriter, *http.Request, *Session)

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })

	mux.HandleFunc("GET /readyz", a.handleReady)

	mux.HandleFunc("GET /api/state", a.handleState)
	mux.HandleFunc("POST /api/setup", a.handleSetup)
	mux.HandleFunc("POST /api/register", a.handleRegister)
	mux.HandleFunc("POST /api/login", a.handleLogin)
	mux.HandleFunc("POST /api/logout", a.handleLogout)
	mux.HandleFunc("POST /api/account/password", a.auth(a.handleChangePassword))
	mux.HandleFunc("PUT /api/account/theme", a.auth(a.handleSetTheme))

	mux.HandleFunc("GET /api/vault", a.auth(a.handleVault))
	mux.HandleFunc("GET /api/sites", a.auth(a.handleSites))
	mux.HandleFunc("GET /api/fill/{id}", a.auth(a.handleFill))
	mux.HandleFunc("GET /api/passwords/{id}", a.auth(a.handleGetPassword))
	mux.HandleFunc("POST /api/passwords", a.auth(a.handleSavePassword))
	mux.HandleFunc("PUT /api/passwords/{id}", a.auth(a.handleSavePassword))
	mux.HandleFunc("DELETE /api/passwords/{id}", a.auth(a.handleDeletePassword))
	mux.HandleFunc("POST /api/passwords/{id}/move", a.auth(a.handleMovePassword))
	mux.HandleFunc("PUT /api/passwords/{id}/favorite", a.auth(a.handleFavorite("passwords")))
	mux.HandleFunc("GET /api/users/shareable", a.auth(a.handleShareableUsers))
	mux.HandleFunc("POST /api/passwords/{id}/shares", a.auth(a.handleCreateShare))
	mux.HandleFunc("DELETE /api/passwords/{id}/shares/{username}", a.auth(a.handleRevokeShare))
	mux.HandleFunc("POST /api/folders", a.auth(a.handleCreateFolder))
	mux.HandleFunc("PUT /api/folders/{id}", a.auth(a.handleRenameFolder))
	mux.HandleFunc("DELETE /api/folders/{id}", a.auth(a.handleDeleteFolder))
	mux.HandleFunc("PUT /api/folders/{id}/favorite", a.auth(a.handleFavorite("folders")))
	// Credential-authenticated, cookie-free endpoints for the extension and
	// scheduled backups (see sameOrigin).
	mux.HandleFunc("POST /api/export", a.handleExport)
	mux.HandleFunc("/api/backup-all", a.handleBackupAll) // any method: 404 unless allowed, so it can't be probed
	mux.HandleFunc("GET /api/generate", a.auth(a.handleGenerate))
	mux.HandleFunc("POST /api/backup", a.auth(a.handleBackup))
	mux.HandleFunc("POST /api/restore", a.auth(a.handleRestore))

	mux.HandleFunc("GET /api/admin/users", a.admin(a.handleListUsers))
	mux.HandleFunc("POST /api/admin/users/{id}/password", a.admin(a.handleAdminResetPassword))
	mux.HandleFunc("PUT /api/admin/icon", a.admin(a.handleSetAppIcon))

	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) { writeError(w, http.StatusNotFound, "Not found.") })
	mux.Handle("/", spaHandler())
	return securityHeaders(sameOrigin(a.requireDB(mux)))
}

func (a *App) auth(h authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s, err := a.currentSession(r)
		if err != nil {
			serverError(w, err)
			return
		}
		if s == nil {
			a.clearCookie(w)
			writeError(w, http.StatusUnauthorized, "Your session has expired. Please log in again.")
			return
		}
		h(w, r, s)
	}
}

func (a *App) admin(h authedHandler) http.HandlerFunc {
	return a.auth(func(w http.ResponseWriter, r *http.Request, s *Session) {
		if !s.IsAdmin {
			writeError(w, http.StatusForbidden, "Admins only.")
			return
		}
		h(w, r, s)
	})
}

// sameOrigin rejects cross-site state-changing requests. Combined with
// SameSite=Lax cookies this is the CSRF protection.
//
// originExempt lists the only paths that skip the check. They ignore cookies
// entirely and authenticate with credentials in the request body, so there is
// no ambient authority for a cross-site page to ride on, and the browser
// extension calls them from a chrome-extension:// origin. Keep this an exact
// allow-list; never add a path that reads the session cookie.
//
// The handlers' requirement of Content-Type: application/json is load-bearing:
// a cross-site page cannot send that type without a CORS preflight, and
// passman answers preflights without CORS headers, so the browser blocks it.
// Do not relax readJSON for these paths. As a second guard, requests the
// browser marks Sec-Fetch-Site: cross-site are refused unless they come from
// an extension origin.
var originExempt = map[string]bool{
	"/api/export":     true,
	"/api/backup-all": true,
}

func sameOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if originExempt[r.URL.Path] {
			if r.Header.Get("Sec-Fetch-Site") == "cross-site" && !strings.HasPrefix(r.Header.Get("Origin"), "chrome-extension://") {
				writeError(w, http.StatusForbidden, "Cross-origin request rejected.")
				return
			}
		} else if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if o := r.Header.Get("Origin"); o != "" {
				if u, err := url.Parse(o); err != nil || u.Host != r.Host {
					writeError(w, http.StatusForbidden, "Cross-origin request rejected.")
					return
				}
			}
			if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
				writeError(w, http.StatusForbidden, "Cross-origin request rejected.")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// spaHandler serves the built frontend; unknown paths get index.html so
// client-side routes like /folders/<id> can be bookmarked and refreshed.
func spaHandler() http.Handler {
	dist, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	index, err := fs.ReadFile(dist, "index.html")
	if err != nil {
		log.Fatal("frontend not built: web/dist/index.html missing")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		p := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if p != "" && p != "index.html" {
			if data, err := fs.ReadFile(dist, p); err == nil {
				if ct := mime.TypeByExtension(path.Ext(p)); ct != "" {
					w.Header().Set("Content-Type", ct)
				}
				if strings.HasPrefix(p, "assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				w.Write(data)
				return
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(index)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func serverError(w http.ResponseWriter, err error) {
	log.Printf("error: %v", err)
	if dbUnavailable(err) {
		writeDBNotReady(w)
		return
	}
	writeError(w, http.StatusInternalServerError, "Something went wrong on the server.")
}

// writeDBNotReady is the one 503 answer for "the database can't be reached",
// shared by the startup gate and runtime failures.
func writeDBNotReady(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	writeError(w, http.StatusServiceUnavailable, "The database is not ready yet. Please try again shortly.")
}

// dbUnavailable reports whether err means the database could not be reached
// (as opposed to a query or data error): failed connects, network errors,
// acquire timeouts, a closed pool, or Postgres shutting down / refusing.
func dbUnavailable(err error) bool {
	if err == nil {
		return false
	}
	var ce *pgconn.ConnectError
	if errors.As(err, &ce) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, puddle.ErrClosedPool) {
		return true
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		// 08 connection exception, 53300 too many connections, 57P01-03 shutdown/startup.
		return strings.HasPrefix(pe.Code, "08") || pe.Code == "53300" || pe.Code == "57P01" || pe.Code == "57P02" || pe.Code == "57P03"
	}
	return false
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		writeError(w, http.StatusUnsupportedMediaType, "Expected JSON.")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request.")
		return false
	}
	return true
}
