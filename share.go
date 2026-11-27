package main

import (
	"context"
	"crypto/ecdh"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const sharedFolderName = "Shared with me"

func pwRecordAAD(ownerID int64, pwID string) []byte {
	return []byte(fmt.Sprintf("pw:%d:%s", ownerID, strings.ToLower(pwID)))
}

func ownerKeyAAD(ownerID int64, pwID string) []byte {
	return []byte(fmt.Sprintf("pw_key:%d:%s", ownerID, strings.ToLower(pwID)))
}

func shareKeyAAD(ownerID int64, pwID string, recipientID int64) []byte {
	return []byte(fmt.Sprintf("share_key:%d:%s:%d", ownerID, strings.ToLower(pwID), recipientID))
}

// openPasswordData decrypts an owned password record. Unshared entries are
// encrypted directly under the owner's DEK; shared entries are encrypted under
// a per-item key wrapped with the owner's DEK.
func (v vault) openPasswordData(pwID string, data, ownerWrappedKey []byte) (*Record, []byte, error) {
	key := v.dek
	var itemKey []byte
	if len(ownerWrappedKey) > 0 {
		var err error
		itemKey, err = open(v.dek, ownerWrappedKey, ownerKeyAAD(v.userID, pwID))
		if err != nil {
			return nil, nil, fmt.Errorf("unwrap item key %s: %w", pwID, err)
		}
		key = itemKey
	}
	b, err := open(key, data, pwRecordAAD(v.userID, pwID))
	if err != nil {
		return nil, nil, fmt.Errorf("decrypt password %s: %w", pwID, err)
	}
	var rec Record
	if err := json.Unmarshal(b, &rec); err != nil {
		return nil, nil, err
	}
	return &rec, itemKey, nil
}

// sealPasswordData encrypts an owned password record under itemKey when shared,
// or under the owner's DEK when unshared.
func (v vault) sealPasswordData(pwID string, rec *Record, itemKey []byte) []byte {
	b, _ := json.Marshal(rec)
	key := v.dek
	if len(itemKey) > 0 {
		key = itemKey
	}
	return seal(key, b, pwRecordAAD(v.userID, pwID))
}

func openSharedRecord(sharePriv *ecdh.PrivateKey, ownerID int64, pwID string, recipientID int64, data, recipientWrappedKey []byte) (*Record, error) {
	itemKey, err := shareOpen(sharePriv, recipientWrappedKey, shareKeyAAD(ownerID, pwID, recipientID))
	if err != nil {
		return nil, fmt.Errorf("unwrap shared key %s: %w", pwID, err)
	}
	b, err := open(itemKey, data, pwRecordAAD(ownerID, pwID))
	if err != nil {
		return nil, fmt.Errorf("decrypt shared password %s: %w", pwID, err)
	}
	var rec Record
	if err := json.Unmarshal(b, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

// openSharePriv loads and decrypts the user's X25519 sharing private key,
// lazily generating the keypair if the user had an active session from before
// sharing existed.
func (v vault) openSharePriv(ctx context.Context, q querier) (*ecdh.PrivateKey, error) {
	u, err := userByID(ctx, q, v.userID)
	if err != nil {
		return nil, err
	}
	if err := ensureShareKeypair(ctx, q, u, v.dek); err != nil {
		return nil, err
	}
	raw, err := open(v.dek, u.SharePriv, sharePrivAAD(u.Username))
	if err != nil {
		return nil, fmt.Errorf("decrypt share key for %s: %w", u.Username, err)
	}
	return ecdh.X25519().NewPrivateKey(raw)
}

// openSharePrivReadOnly loads and decrypts the user's sharing private key
// without writing to the database. Returns (nil, nil) if the user has no
// sharing keypair yet (and therefore cannot have any shares).
func (v vault) openSharePrivReadOnly(ctx context.Context, q querier) (*ecdh.PrivateKey, error) {
	u, err := userByID(ctx, q, v.userID)
	if err != nil {
		return nil, err
	}
	if len(u.SharePriv) == 0 {
		return nil, nil
	}
	raw, err := open(v.dek, u.SharePriv, sharePrivAAD(u.Username))
	if err != nil {
		return nil, fmt.Errorf("decrypt share key for %s: %w", u.Username, err)
	}
	return ecdh.X25519().NewPrivateKey(raw)
}

// placePendingShares moves any newly received shares (placed = false) into the
// recipient's root-level "Shared with me" folder, creating that folder if it
// does not already exist.
func placePendingShares(ctx context.Context, db *pgxpool.Pool, v vault) error {
	var pending bool
	if err := db.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM password_shares WHERE recipient_id = $1 AND NOT placed)`,
		v.userID,
	).Scan(&pending); err != nil || !pending {
		return err
	}

	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	// Serialize concurrent first-loads for the same user so we don't create
	// duplicate "Shared with me" folders.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7243002, $1::int)`, int32(v.userID)); err != nil {
		return err
	}

	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM password_shares WHERE recipient_id = $1 AND NOT placed)`,
		v.userID,
	).Scan(&pending); err != nil || !pending {
		return err
	}

	var targetFolderID string
	rows, err := tx.Query(ctx, `SELECT id::text, label FROM folders WHERE user_id = $1 AND parent_id IS NULL ORDER BY created_at`, v.userID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var fid string
		var encLabel []byte
		if err := rows.Scan(&fid, &encLabel); err != nil {
			rows.Close()
			return err
		}
		label, err := v.openLabel(fid, encLabel)
		if err != nil {
			rows.Close()
			return err
		}
		if strings.EqualFold(strings.TrimSpace(label), sharedFolderName) {
			targetFolderID = fid
			break
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	if targetFolderID == "" {
		targetFolderID = newUUID()
		if _, err := tx.Exec(ctx,
			`INSERT INTO folders (user_id, id, parent_id, label, revision) VALUES ($1, $2::uuid, NULL, $3, $4::uuid)`,
			v.userID, targetFolderID, v.sealLabel(targetFolderID, sharedFolderName), newUUID(),
		); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(ctx,
		`UPDATE password_shares SET folder_id = $2::uuid, placed = true, updated_at = now()
		 WHERE recipient_id = $1 AND NOT placed`,
		v.userID, targetFolderID,
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

type sharedPasswordEntry struct {
	LinkID   string
	SourceID string
	Revision string
	Owner    string
	Folder   string
	Favorite bool
	Risk     int16
	Updated  time.Time
	Record   *Record
}

func (e *sharedPasswordEntry) toDetail() *passwordDetail {
	rec := e.Record
	cf := rec.CustomFields
	if cf == nil {
		cf = []CustomField{}
	}
	return &passwordDetail{
		passwordRow: passwordRow{
			ID:          e.LinkID,
			Folder:      e.Folder,
			Label:       rec.Label,
			Health:      healthColor(e.Risk, 1),
			Favorite:    e.Favorite,
			HasUsername: rec.Username != "",
			Icon:        rec.Icon,
			Updated:     e.Updated,
			ReadOnly:    true,
			SharedBy:    e.Owner,
		},
		Username:     rec.Username,
		Password:     rec.Password,
		URL:          rec.URL,
		Notes:        rec.Notes,
		CustomFields: cf,
	}
}

const sharedPasswordSelect = `
	SELECT ps.id::text, ps.owner_id, ps.password_id::text, p.revision::text, u.username,
	       coalesce(ps.folder_id::text, ''), ps.favorite, ps.wrapped_key, p.data, p.risk, p.updated_at
	FROM password_shares ps
	JOIN passwords p ON p.user_id = ps.owner_id AND p.id = ps.password_id
	JOIN users u ON u.id = ps.owner_id
	WHERE ps.recipient_id = $1`

func (v vault) listSharedPasswords(ctx context.Context, q querier, readOnlyDB bool) ([]sharedPasswordEntry, error) {
	rows, err := q.Query(ctx, sharedPasswordSelect+` ORDER BY ps.created_at`, v.userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type rawRow struct {
		linkID     string
		ownerID    int64
		passwordID string
		revision   string
		owner      string
		folder     string
		favorite   bool
		wrappedKey []byte
		data       []byte
		risk       int16
		updated    time.Time
	}
	var raw []rawRow
	for rows.Next() {
		var r rawRow
		if err := rows.Scan(&r.linkID, &r.ownerID, &r.passwordID, &r.revision, &r.owner,
			&r.folder, &r.favorite, &r.wrappedKey, &r.data, &r.risk, &r.updated); err != nil {
			return nil, err
		}
		raw = append(raw, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}

	var priv *ecdh.PrivateKey
	if readOnlyDB {
		priv, err = v.openSharePrivReadOnly(ctx, q)
	} else {
		priv, err = v.openSharePriv(ctx, q)
	}
	if err != nil {
		return nil, err
	}
	if priv == nil {
		return nil, errors.New("missing sharing private key for user with active shares")
	}

	out := make([]sharedPasswordEntry, 0, len(raw))
	for _, r := range raw {
		rec, err := openSharedRecord(priv, r.ownerID, r.passwordID, v.userID, r.data, r.wrappedKey)
		if err != nil {
			return nil, err
		}
		out = append(out, sharedPasswordEntry{
			LinkID:   r.linkID,
			SourceID: r.passwordID,
			Revision: r.revision,
			Owner:    r.owner,
			Folder:   r.folder,
			Favorite: r.favorite,
			Risk:     r.risk,
			Updated:  r.updated,
			Record:   rec,
		})
	}
	return out, nil
}

func (v vault) getSharedPassword(ctx context.Context, q querier, linkID string) (*sharedPasswordEntry, error) {
	var (
		e          sharedPasswordEntry
		ownerID    int64
		wrappedKey []byte
		data       []byte
	)
	err := q.QueryRow(ctx, sharedPasswordSelect+` AND ps.id = $2::uuid`, v.userID, linkID).Scan(
		&e.LinkID, &ownerID, &e.SourceID, &e.Revision, &e.Owner,
		&e.Folder, &e.Favorite, &wrappedKey, &data, &e.Risk, &e.Updated,
	)
	if err != nil {
		return nil, err
	}
	priv, err := v.openSharePriv(ctx, q)
	if err != nil {
		return nil, err
	}
	rec, err := openSharedRecord(priv, ownerID, e.SourceID, v.userID, data, wrappedKey)
	if err != nil {
		return nil, err
	}
	e.Record = rec
	return &e, nil
}

func listPasswordRecipients(ctx context.Context, q querier, ownerID int64, pwID string) ([]string, error) {
	rows, err := q.Query(ctx,
		`SELECT u.username FROM password_shares ps
		 JOIN users u ON u.id = ps.recipient_id
		 WHERE ps.owner_id = $1 AND ps.password_id = $2::uuid
		 ORDER BY lower(u.username)`, ownerID, pwID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// --- HTTP handlers ---

type shareableUser struct {
	Username string `json:"username"`
	Ready    bool   `json:"ready"`
}

func (a *App) handleShareableUsers(w http.ResponseWriter, r *http.Request, s *Session) {
	rows, err := a.db().Query(r.Context(),
		`SELECT username, share_pub IS NOT NULL FROM users WHERE id <> $1 ORDER BY lower(username)`, s.UserID)
	if err != nil {
		serverError(w, err)
		return
	}
	defer rows.Close()
	users := []shareableUser{}
	for rows.Next() {
		var u shareableUser
		if err := rows.Scan(&u.Username, &u.Ready); err != nil {
			serverError(w, err)
			return
		}
		users = append(users, u)
	}
	if err := rows.Err(); err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": users})
}

type shareRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (a *App) handleCreateShare(w http.ResponseWriter, r *http.Request, s *Session) {
	pwID := r.PathValue("id")
	if !uuidRe.MatchString(pwID) {
		writeError(w, http.StatusNotFound, "Not found.")
		return
	}
	var req shareRequest
	if !readJSON(w, r, &req) {
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" {
		writeError(w, http.StatusBadRequest, "Choose a user to share with.")
		return
	}
	if !a.reauth(w, r, s, req.Password) {
		return
	}

	ctx := r.Context()
	recipient, err := userByName(ctx, a.db(), req.Username)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "User not found.")
		return
	} else if err != nil {
		serverError(w, err)
		return
	}
	if recipient.ID == s.UserID {
		writeError(w, http.StatusBadRequest, "You can't share a password with yourself.")
		return
	}
	if len(recipient.SharePub) == 0 {
		writeError(w, http.StatusConflict, fmt.Sprintf("%s needs to log in once before passwords can be shared with them.", recipient.Username))
		return
	}
	recipientPub, err := ecdh.X25519().NewPublicKey(recipient.SharePub)
	if err != nil {
		serverError(w, err)
		return
	}

	v := s.vault()
	tx, err := a.db().Begin(ctx)
	if err != nil {
		serverError(w, err)
		return
	}
	defer tx.Rollback(ctx)

	var data, ownerWrappedKey []byte
	err = tx.QueryRow(ctx,
		`SELECT data, wrapped_key FROM passwords WHERE user_id = $1 AND id = $2::uuid FOR UPDATE`,
		v.userID, pwID,
	).Scan(&data, &ownerWrappedKey)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "Not found.")
		return
	} else if err != nil {
		serverError(w, err)
		return
	}

	rec, itemKey, err := v.openPasswordData(pwID, data, ownerWrappedKey)
	if err != nil {
		serverError(w, err)
		return
	}
	if len(itemKey) == 0 {
		itemKey = randomBytes(keyLen)
		newData := v.sealPasswordData(pwID, rec, itemKey)
		newOwnerWrapped := seal(v.dek, itemKey, ownerKeyAAD(v.userID, pwID))
		if _, err := tx.Exec(ctx,
			`UPDATE passwords SET data = $3, wrapped_key = $4 WHERE user_id = $1 AND id = $2::uuid`,
			v.userID, pwID, newData, newOwnerWrapped,
		); err != nil {
			serverError(w, err)
			return
		}
	}

	recipientWrapped, err := shareSeal(recipientPub, itemKey, shareKeyAAD(v.userID, pwID, recipient.ID))
	if err != nil {
		serverError(w, err)
		return
	}
	_, err = tx.Exec(ctx,
		`INSERT INTO password_shares (id, owner_id, password_id, recipient_id, placed, wrapped_key)
		 VALUES ($1::uuid, $2, $3::uuid, $4, false, $5)`,
		newUUID(), v.userID, pwID, recipient.ID, recipientWrapped,
	)
	if isUniqueViolation(err) {
		writeError(w, http.StatusConflict, fmt.Sprintf("Already shared with %s.", recipient.Username))
		return
	} else if err != nil {
		serverError(w, err)
		return
	}

	sharedWith, err := listPasswordRecipients(ctx, tx, v.userID, pwID)
	if err != nil {
		serverError(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sharedWith": sharedWith})
}

func (a *App) handleRevokeShare(w http.ResponseWriter, r *http.Request, s *Session) {
	pwID := r.PathValue("id")
	username := strings.TrimSpace(r.PathValue("username"))
	if !uuidRe.MatchString(pwID) || username == "" {
		writeError(w, http.StatusNotFound, "Not found.")
		return
	}
	ctx := r.Context()
	target, err := userByName(ctx, a.db(), username)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "Not found.")
		return
	} else if err != nil {
		serverError(w, err)
		return
	}

	v := s.vault()
	tx, err := a.db().Begin(ctx)
	if err != nil {
		serverError(w, err)
		return
	}
	defer tx.Rollback(ctx)

	var data, ownerWrappedKey []byte
	err = tx.QueryRow(ctx,
		`SELECT data, wrapped_key FROM passwords WHERE user_id = $1 AND id = $2::uuid FOR UPDATE`,
		v.userID, pwID,
	).Scan(&data, &ownerWrappedKey)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "Not found.")
		return
	} else if err != nil {
		serverError(w, err)
		return
	}

	tag, err := tx.Exec(ctx,
		`DELETE FROM password_shares WHERE owner_id = $1 AND password_id = $2::uuid AND recipient_id = $3`,
		v.userID, pwID, target.ID,
	)
	if err != nil {
		serverError(w, err)
		return
	}
	if tag.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "Not found.")
		return
	}

	rec, _, err := v.openPasswordData(pwID, data, ownerWrappedKey)
	if err != nil {
		serverError(w, err)
		return
	}

	type remRecipient struct {
		id  int64
		pub []byte
	}
	rows, err := tx.Query(ctx,
		`SELECT ps.recipient_id, u.share_pub
		 FROM password_shares ps JOIN users u ON u.id = ps.recipient_id
		 WHERE ps.owner_id = $1 AND ps.password_id = $2::uuid`,
		v.userID, pwID,
	)
	if err != nil {
		serverError(w, err)
		return
	}
	var remaining []remRecipient
	for rows.Next() {
		var rr remRecipient
		if err := rows.Scan(&rr.id, &rr.pub); err != nil {
			rows.Close()
			serverError(w, err)
			return
		}
		remaining = append(remaining, rr)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		serverError(w, err)
		return
	}

	if len(remaining) == 0 {
		// No remaining recipients: revert to plain owner DEK encryption.
		newData := v.sealPasswordData(pwID, rec, nil)
		if _, err := tx.Exec(ctx,
			`UPDATE passwords SET data = $3, wrapped_key = NULL WHERE user_id = $1 AND id = $2::uuid`,
			v.userID, pwID, newData,
		); err != nil {
			serverError(w, err)
			return
		}
	} else {
		// Rotate item key so the revoked user's old wrapped key cannot decrypt future updates.
		newItemKey := randomBytes(keyLen)
		newData := v.sealPasswordData(pwID, rec, newItemKey)
		newOwnerWrapped := seal(v.dek, newItemKey, ownerKeyAAD(v.userID, pwID))
		if _, err := tx.Exec(ctx,
			`UPDATE passwords SET data = $3, wrapped_key = $4 WHERE user_id = $1 AND id = $2::uuid`,
			v.userID, pwID, newData, newOwnerWrapped,
		); err != nil {
			serverError(w, err)
			return
		}
		for _, rr := range remaining {
			pub, err := ecdh.X25519().NewPublicKey(rr.pub)
			if err != nil {
				serverError(w, err)
				return
			}
			wrapped, err := shareSeal(pub, newItemKey, shareKeyAAD(v.userID, pwID, rr.id))
			if err != nil {
				serverError(w, err)
				return
			}
			if _, err := tx.Exec(ctx,
				`UPDATE password_shares SET wrapped_key = $4 WHERE owner_id = $1 AND password_id = $2::uuid AND recipient_id = $3`,
				v.userID, pwID, rr.id, wrapped,
			); err != nil {
				serverError(w, err)
				return
			}
		}
	}

	sharedWith, err := listPasswordRecipients(ctx, tx, v.userID, pwID)
	if err != nil {
		serverError(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sharedWith": sharedWith})
}
