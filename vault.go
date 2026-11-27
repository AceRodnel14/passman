package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const rootFolderID = "00000000-0000-0000-0000-000000000000"

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

type CustomField struct {
	Label string `json:"label"`
	Type  string `json:"type"`
	Value string `json:"value"`
}

// Record is everything about a password entry that gets encrypted as one blob.
type Record struct {
	Label        string        `json:"label"`
	Username     string        `json:"username"`
	Password     string        `json:"password"`
	URL          string        `json:"url"`
	Notes        string        `json:"notes"`
	CustomFields []CustomField `json:"customFields"`
	Icon         *Icon         `json:"icon,omitempty"`
}

func (rec *Record) normalize() error {
	rec.Label = strings.TrimSpace(rec.Label)
	rec.Username = strings.TrimSpace(rec.Username)
	rec.URL = strings.TrimSpace(rec.URL)
	if rec.Label == "" {
		return errors.New("Name is required.")
	}
	if rec.Password == "" {
		return errors.New("Password is required.")
	}
	icon, err := normalizeIcon(rec.Icon)
	if err != nil {
		return err
	}
	rec.Icon = icon
	fields := rec.CustomFields[:0]
	for _, f := range rec.CustomFields {
		f.Label = strings.TrimSpace(f.Label)
		if f.Label == "" && f.Value == "" {
			continue
		}
		if f.Label == "" {
			return errors.New("Every custom field needs a name.")
		}
		if f.Type != "secret" {
			f.Type = "text"
		}
		fields = append(fields, f)
	}
	rec.CustomFields = fields
	if rec.CustomFields == nil {
		rec.CustomFields = []CustomField{}
	}
	return nil
}

// vault scopes crypto and queries to one user.
type vault struct {
	userID int64
	dek    []byte
}

func (s *Session) vault() vault { return vault{userID: s.UserID, dek: s.DEK} }

func (v vault) aad(kind, id string) []byte {
	return []byte(fmt.Sprintf("%s:%d:%s", kind, v.userID, strings.ToLower(id)))
}

func (v vault) sealLabel(id, label string) []byte {
	return seal(v.dek, []byte(label), v.aad("folder", id))
}

func (v vault) openLabel(id string, data []byte) (string, error) {
	b, err := open(v.dek, data, v.aad("folder", id))
	if err != nil {
		return "", fmt.Errorf("decrypt folder %s: %w", id, err)
	}
	return string(b), nil
}

// nullFolder maps the API/backup representation of root to SQL NULL.
func nullFolder(id string) *string {
	if id == "" || id == rootFolderID {
		return nil
	}
	return &id
}

func folderExists(ctx context.Context, q querier, userID int64, id string) (bool, error) {
	if nullFolder(id) == nil {
		return true, nil
	}
	if !uuidRe.MatchString(id) {
		return false, nil
	}
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM folders WHERE user_id = $1 AND id = $2::uuid)`, userID, id).Scan(&ok)
	return ok, err
}

// --- response types ---

type folderView struct {
	ID       string    `json:"id"`
	Parent   string    `json:"parent"`
	Label    string    `json:"label"`
	Favorite bool      `json:"favorite"`
	Updated  time.Time `json:"updated"`
}

type passwordRow struct {
	ID          string    `json:"id"`
	Folder      string    `json:"folder"`
	Label       string    `json:"label"`
	Health      string    `json:"health"`
	Favorite    bool      `json:"favorite"`
	HasUsername bool      `json:"hasUsername"`
	Icon        *Icon     `json:"icon"`
	Updated     time.Time `json:"updated"`
	ReadOnly    bool      `json:"readOnly,omitempty"`
	SharedBy    string    `json:"sharedBy,omitempty"`
	SharedWith  []string  `json:"sharedWith,omitempty"`
}

type passwordDetail struct {
	passwordRow
	Username     string        `json:"username"`
	Password     string        `json:"password"`
	URL          string        `json:"url"`
	Notes        string        `json:"notes"`
	CustomFields []CustomField `json:"customFields"`
}

func healthColor(risk int16, shared int64) string {
	switch {
	case risk == riskWeak:
		return "red"
	case risk == riskUsername:
		return "orange"
	case shared > 1:
		return "yellow"
	}
	return "green"
}

const passwordSelect = `
	SELECT p.id::text, coalesce(p.folder_id::text, ''), p.data, p.wrapped_key, p.risk, p.favorite, p.updated_at,
	       (SELECT count(*) FROM passwords q WHERE q.user_id = p.user_id AND q.fingerprint = p.fingerprint),
	       coalesce((SELECT array_agg(u.username ORDER BY lower(u.username))
	                 FROM password_shares ps JOIN users u ON u.id = ps.recipient_id
	                 WHERE ps.owner_id = p.user_id AND ps.password_id = p.id), ARRAY[]::text[])
	FROM passwords p WHERE p.user_id = $1`

func (v vault) scanPassword(row pgx.Row) (*passwordDetail, error) {
	var (
		d          passwordDetail
		data       []byte
		wrappedKey []byte
		risk       int16
		shared     int64
		sharedWith []string
	)
	if err := row.Scan(&d.ID, &d.Folder, &data, &wrappedKey, &risk, &d.Favorite, &d.Updated, &shared, &sharedWith); err != nil {
		return nil, err
	}
	rec, _, err := v.openPasswordData(d.ID, data, wrappedKey)
	if err != nil {
		return nil, err
	}
	d.Label, d.Username, d.Password, d.URL, d.Notes = rec.Label, rec.Username, rec.Password, rec.URL, rec.Notes
	d.CustomFields = rec.CustomFields
	if d.CustomFields == nil {
		d.CustomFields = []CustomField{}
	}
	d.HasUsername = rec.Username != ""
	d.Icon = rec.Icon
	d.Health = healthColor(risk, shared)
	if len(sharedWith) > 0 {
		d.SharedWith = sharedWith
	}
	return &d, nil
}

// --- handlers ---

// handleVault returns every folder and password row (no secrets) so the
// client can navigate folders instantly without further round trips.
func (a *App) handleVault(w http.ResponseWriter, r *http.Request, s *Session) {
	v := s.vault()
	ctx := r.Context()
	if err := placePendingShares(ctx, a.db(), v); err != nil {
		serverError(w, err)
		return
	}
	folders := []folderView{}
	rows, err := a.db().Query(ctx,
		`SELECT id::text, coalesce(parent_id::text, ''), label, favorite, updated_at FROM folders WHERE user_id = $1`, v.userID)
	if err != nil {
		serverError(w, err)
		return
	}
	for rows.Next() {
		var f folderView
		var label []byte
		if err := rows.Scan(&f.ID, &f.Parent, &label, &f.Favorite, &f.Updated); err != nil {
			serverError(w, err)
			return
		}
		if f.Label, err = v.openLabel(f.ID, label); err != nil {
			serverError(w, err)
			return
		}
		folders = append(folders, f)
	}
	if err := rows.Err(); err != nil {
		serverError(w, err)
		return
	}

	passwords := []passwordRow{}
	rows, err = a.db().Query(ctx, passwordSelect, v.userID)
	if err != nil {
		serverError(w, err)
		return
	}
	for rows.Next() {
		d, err := v.scanPassword(rows)
		if err != nil {
			serverError(w, err)
			return
		}
		passwords = append(passwords, d.passwordRow)
	}
	if err := rows.Err(); err != nil {
		serverError(w, err)
		return
	}

	sharedEntries, err := v.listSharedPasswords(ctx, a.db(), false)
	if err != nil {
		serverError(w, err)
		return
	}
	for i := range sharedEntries {
		passwords = append(passwords, sharedEntries[i].toDetail().passwordRow)
	}
	writeJSON(w, http.StatusOK, map[string]any{"folders": folders, "passwords": passwords})
}

func (a *App) handleGetPassword(w http.ResponseWriter, r *http.Request, s *Session) {
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		writeError(w, http.StatusNotFound, "Not found.")
		return
	}
	v := s.vault()
	d, err := v.scanPassword(a.db().QueryRow(r.Context(), passwordSelect+` AND p.id = $2::uuid`, v.userID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		se, serr := v.getSharedPassword(r.Context(), a.db(), id)
		if errors.Is(serr, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Not found.")
			return
		} else if serr != nil {
			serverError(w, serr)
			return
		}
		writeJSON(w, http.StatusOK, se.toDetail())
		return
	} else if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

type passwordInput struct {
	Record
	Folder string `json:"folder"`
	// LoginPassword is the login password, required on PUT only when the
	// folder changes. (Not "password": that is the entry's own secret.)
	LoginPassword string `json:"loginPassword"`
}

func (a *App) handleSavePassword(w http.ResponseWriter, r *http.Request, s *Session) {
	var in passwordInput
	if !readJSON(w, r, &in) {
		return
	}
	if err := in.normalize(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	v := s.vault()
	id := r.PathValue("id")
	creating := id == ""
	var itemKey []byte
	if creating {
		id = newUUID()
	} else {
		if !uuidRe.MatchString(id) {
			writeError(w, http.StatusNotFound, "Not found.")
			return
		}
		var current *string
		var ownerWrappedKey []byte
		err := a.db().QueryRow(ctx, `SELECT folder_id::text, wrapped_key FROM passwords WHERE user_id = $1 AND id = $2::uuid`, v.userID, id).Scan(&current, &ownerWrappedKey)
		if errors.Is(err, pgx.ErrNoRows) {
			var isShared bool
			if err := a.db().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM password_shares WHERE recipient_id = $1 AND id = $2::uuid)`, v.userID, id).Scan(&isShared); err != nil {
				serverError(w, err)
				return
			}
			if isShared {
				writeError(w, http.StatusForbidden, "Shared passwords are read-only.")
				return
			}
			writeError(w, http.StatusNotFound, "Not found.")
			return
		} else if err != nil {
			serverError(w, err)
			return
		}
		// Moving an entry needs the login password; editing in place does not.
		if folderChanged(current, in.Folder) && !a.reauth(w, r, s, in.LoginPassword) {
			return
		}
		if len(ownerWrappedKey) > 0 {
			itemKey, err = open(v.dek, ownerWrappedKey, ownerKeyAAD(v.userID, id))
			if err != nil {
				serverError(w, err)
				return
			}
		}
	}
	if ok, err := folderExists(ctx, a.db(), v.userID, in.Folder); err != nil {
		serverError(w, err)
		return
	} else if !ok {
		writeError(w, http.StatusBadRequest, "That folder doesn't exist.")
		return
	}
	data := v.sealPasswordData(id, &in.Record, itemKey)
	fp := fingerprint(v.dek, in.Password)
	risk := passwordRisk(in.Password, in.Username)

	if creating {
		_, err := a.db().Exec(ctx,
			`INSERT INTO passwords (user_id, id, folder_id, data, fingerprint, risk, revision)
			 VALUES ($1, $2::uuid, $3::uuid, $4, $5, $6, $7::uuid)`,
			v.userID, id, nullFolder(in.Folder), data, fp, risk, newUUID())
		if err != nil {
			serverError(w, err)
			return
		}
	} else {
		tag, err := a.db().Exec(ctx,
			`UPDATE passwords SET folder_id = $3::uuid, data = $4, fingerprint = $5, risk = $6, revision = $7::uuid, updated_at = now()
			 WHERE user_id = $1 AND id = $2::uuid`,
			v.userID, id, nullFolder(in.Folder), data, fp, risk, newUUID())
		if err != nil {
			serverError(w, err)
			return
		}
		if tag.RowsAffected() == 0 {
			writeError(w, http.StatusNotFound, "Not found.")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (a *App) handleDeletePassword(w http.ResponseWriter, r *http.Request, s *Session) {
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		writeError(w, http.StatusNotFound, "Not found.")
		return
	}
	tag, err := a.db().Exec(r.Context(), `DELETE FROM passwords WHERE user_id = $1 AND id = $2::uuid`, s.UserID, id)
	if err != nil {
		serverError(w, err)
		return
	}
	if tag.RowsAffected() == 0 {
		if _, err := a.db().Exec(r.Context(), `DELETE FROM password_shares WHERE recipient_id = $1 AND id = $2::uuid`, s.UserID, id); err != nil {
			serverError(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleFavorite(table string) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, s *Session) {
		var req struct{ Favorite bool }
		if !readJSON(w, r, &req) {
			return
		}
		id := r.PathValue("id")
		if !uuidRe.MatchString(id) {
			writeError(w, http.StatusNotFound, "Not found.")
			return
		}
		// table is one of two constants chosen in routes(), never user input.
		tag, err := a.db().Exec(r.Context(),
			`UPDATE `+table+` SET favorite = $3 WHERE user_id = $1 AND id = $2::uuid`, s.UserID, id, req.Favorite)
		if err != nil {
			serverError(w, err)
			return
		}
		if table == "passwords" && tag.RowsAffected() == 0 {
			if _, err := a.db().Exec(r.Context(),
				`UPDATE password_shares SET favorite = $3 WHERE recipient_id = $1 AND id = $2::uuid`, s.UserID, id, req.Favorite); err != nil {
				serverError(w, err)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a *App) handleCreateFolder(w http.ResponseWriter, r *http.Request, s *Session) {
	var req struct{ Label, Parent string }
	if !readJSON(w, r, &req) {
		return
	}
	req.Label = strings.TrimSpace(req.Label)
	if req.Label == "" {
		writeError(w, http.StatusBadRequest, "Folder name is required.")
		return
	}
	v := s.vault()
	if ok, err := folderExists(r.Context(), a.db(), v.userID, req.Parent); err != nil {
		serverError(w, err)
		return
	} else if !ok {
		writeError(w, http.StatusBadRequest, "Parent folder doesn't exist.")
		return
	}
	id := newUUID()
	if _, err := a.db().Exec(r.Context(),
		`INSERT INTO folders (user_id, id, parent_id, label, revision) VALUES ($1, $2::uuid, $3::uuid, $4, $5::uuid)`,
		v.userID, id, nullFolder(req.Parent), v.sealLabel(id, req.Label), newUUID()); err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

func (a *App) handleRenameFolder(w http.ResponseWriter, r *http.Request, s *Session) {
	var req struct{ Label string }
	if !readJSON(w, r, &req) {
		return
	}
	req.Label = strings.TrimSpace(req.Label)
	id := r.PathValue("id")
	if req.Label == "" || !uuidRe.MatchString(id) {
		writeError(w, http.StatusBadRequest, "Folder name is required.")
		return
	}
	v := s.vault()
	tag, err := a.db().Exec(r.Context(),
		`UPDATE folders SET label = $3, revision = $4::uuid, updated_at = now() WHERE user_id = $1 AND id = $2::uuid`,
		v.userID, id, v.sealLabel(id, req.Label), newUUID())
	if err != nil {
		serverError(w, err)
		return
	}
	if tag.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "Not found.")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleDeleteFolder(w http.ResponseWriter, r *http.Request, s *Session) {
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		writeError(w, http.StatusNotFound, "Not found.")
		return
	}
	var children int
	err := a.db().QueryRow(r.Context(),
		`SELECT (SELECT count(*) FROM folders WHERE user_id = $1 AND parent_id = $2::uuid)
		      + (SELECT count(*) FROM passwords WHERE user_id = $1 AND folder_id = $2::uuid)
		      + (SELECT count(*) FROM password_shares WHERE recipient_id = $1 AND folder_id = $2::uuid)`, s.UserID, id).Scan(&children)
	if err != nil {
		serverError(w, err)
		return
	}
	if children > 0 {
		writeError(w, http.StatusConflict, "Only empty folders can be deleted.")
		return
	}
	if _, err := a.db().Exec(r.Context(), `DELETE FROM folders WHERE user_id = $1 AND id = $2::uuid`, s.UserID, id); err != nil {
		serverError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleGenerate(w http.ResponseWriter, r *http.Request, s *Session) {
	q := r.URL.Query()
	length, err := strconv.Atoi(strings.TrimSpace(q.Get("length")))
	if err != nil || length < minGenLength || length > maxGenLength {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("Number of characters must be a whole number from %d to %d.", minGenLength, maxGenLength))
		return
	}
	pw := generatePassphrase(length, q.Get("numbers") == "true", q.Get("symbols") == "true")
	writeJSON(w, http.StatusOK, map[string]any{"password": pw})
}

type moveRequest struct {
	Folder   string `json:"folder"`
	Password string `json:"password"`
}

// handleMovePassword moves a record to another folder after re-checking the
// account password. The record blob is not re-encrypted: its AAD is id-only.
// A wrong password is 403, not 401, which the frontend treats as session expiry.
func (a *App) handleMovePassword(w http.ResponseWriter, r *http.Request, s *Session) {
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		writeError(w, http.StatusNotFound, "Not found.")
		return
	}
	var req moveRequest
	if !readJSON(w, r, &req) {
		return
	}
	if !a.reauth(w, r, s, req.Password) {
		return
	}
	ctx := r.Context()
	ok, err := folderExists(ctx, a.db(), s.UserID, req.Folder)
	if err != nil {
		serverError(w, err)
		return
	}
	if !ok {
		writeError(w, http.StatusBadRequest, "That folder doesn't exist.")
		return
	}
	tag, err := a.db().Exec(ctx,
		`UPDATE passwords SET folder_id = $3::uuid, revision = $4::uuid, updated_at = now()
		 WHERE user_id = $1 AND id = $2::uuid`,
		s.UserID, id, nullFolder(req.Folder), newUUID())
	if err != nil {
		serverError(w, err)
		return
	}
	if tag.RowsAffected() == 0 {
		tag, err = a.db().Exec(ctx,
			`UPDATE password_shares SET folder_id = $3::uuid, placed = true, updated_at = now()
			 WHERE recipient_id = $1 AND id = $2::uuid`,
			s.UserID, id, nullFolder(req.Folder))
		if err != nil {
			serverError(w, err)
			return
		}
		if tag.RowsAffected() == 0 {
			writeError(w, http.StatusNotFound, "Not found.")
			return
		}
	}
	folder := ""
	if f := nullFolder(req.Folder); f != nil {
		folder = *f
	}
	writeJSON(w, http.StatusOK, map[string]string{"folder": folder})
}

// reauth re-checks the account password for folder changes. It writes the
// error response and returns false on failure: empty password 400, KDF busy or
// rate limited 429, wrong password 403 (not 401, which the frontend treats as
// session expiry). The attempt counts against the login limiter and is cleared
// on success or released on a server error.
func (a *App) reauth(w http.ResponseWriter, r *http.Request, s *Session, password string) bool {
	if password == "" {
		writeError(w, http.StatusBadRequest, "Password is required.")
		return false
	}
	if !a.kdf.tryAcquire() {
		writeError(w, http.StatusTooManyRequests, "Busy, try again.")
		return false
	}
	defer a.kdf.release()
	key := normUsername(s.Username)
	if !a.limiter.take(key) {
		writeError(w, http.StatusTooManyRequests, "Too many failed attempts. Try again in a few minutes.")
		return false
	}
	u, err := userByID(r.Context(), a.db(), s.UserID)
	if err != nil {
		a.limiter.release(key)
		serverError(w, err)
		return false
	}
	if !checkPassword(password, u.AuthSalt, u.AuthHash) {
		writeError(w, http.StatusForbidden, "Wrong password.")
		return false
	}
	a.limiter.reset(key)
	return true
}

// folderChanged reports whether requested names a different folder than the
// entry's current one (nil is root; "" and the all-zero UUID both mean root).
func folderChanged(current *string, requested string) bool {
	req := nullFolder(requested)
	if current == nil || req == nil {
		return current != req
	}
	return !strings.EqualFold(*current, *req)
}
