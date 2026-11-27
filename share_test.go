package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestShareSealRoundTripAndDomainSeparation(t *testing.T) {
	privB, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	privC, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	itemKey := randomBytes(keyLen)
	aad := shareKeyAAD(1, "11111111-1111-1111-1111-111111111111", 2)

	sealed, err := shareSeal(privB.PublicKey(), itemKey, aad)
	if err != nil {
		t.Fatal(err)
	}
	got, err := shareOpen(privB, sealed, aad)
	if err != nil || !bytes.Equal(got, itemKey) {
		t.Fatalf("shareOpen round trip failed: %v", err)
	}
	if _, err := shareOpen(privC, sealed, aad); err == nil {
		t.Fatal("shareOpen succeeded with wrong private key")
	}
	if _, err := shareOpen(privB, sealed, shareKeyAAD(1, "11111111-1111-1111-1111-111111111111", 3)); err == nil {
		t.Fatal("shareOpen succeeded with wrong AAD")
	}
	if _, err := escrowOpen(privB, sealed, aad); err == nil {
		t.Fatal("escrowOpen opened a shareSeal ciphertext (domain separation broken)")
	}
	if _, err := shareOpen(privB, []byte("short"), aad); err == nil {
		t.Fatal("shareOpen accepted short input")
	}
}

func TestPasswordItemKeyAndRotation(t *testing.T) {
	const pwID = "11111111-1111-1111-1111-111111111111"
	vA := vault{userID: 1, dek: randomBytes(keyLen)}

	// 1. Unshared password encrypted directly with owner DEK.
	orig := &Record{Label: "Router", Username: "admin", Password: "initial-password", URL: "https://router.local"}
	data := vA.sealPasswordData(pwID, orig, nil)
	got, ik, err := vA.openPasswordData(pwID, data, nil)
	if err != nil {
		t.Fatalf("open unshared: %v", err)
	}
	if ik != nil || got.Password != orig.Password {
		t.Fatalf("unexpected unshared result: ik=%v rec=%+v", ik, got)
	}

	// 2. Share with B and C using a per-item key.
	privB, _ := ecdh.X25519().GenerateKey(rand.Reader)
	privC, _ := ecdh.X25519().GenerateKey(rand.Reader)
	itemKey := randomBytes(keyLen)
	ownerWrapped := seal(vA.dek, itemKey, ownerKeyAAD(vA.userID, pwID))
	wrappedB, err := shareSeal(privB.PublicKey(), itemKey, shareKeyAAD(vA.userID, pwID, 2))
	if err != nil {
		t.Fatal(err)
	}
	wrappedC, err := shareSeal(privC.PublicKey(), itemKey, shareKeyAAD(vA.userID, pwID, 3))
	if err != nil {
		t.Fatal(err)
	}

	// Owner updates the password under itemKey; B immediately decrypts the updated value.
	updated := &Record{Label: "Router", Username: "admin", Password: "updated-password", URL: "https://router.local"}
	data = vA.sealPasswordData(pwID, updated, itemKey)

	gotA, ikA, err := vA.openPasswordData(pwID, data, ownerWrapped)
	if err != nil || !bytes.Equal(ikA, itemKey) || gotA.Password != "updated-password" {
		t.Fatalf("owner open shared failed: err=%v rec=%+v", err, gotA)
	}
	gotB, err := openSharedRecord(privB, vA.userID, pwID, 2, data, wrappedB)
	if err != nil || gotB.Password != "updated-password" {
		t.Fatalf("recipient B open failed: err=%v rec=%+v", err, gotB)
	}
	gotC, err := openSharedRecord(privC, vA.userID, pwID, 3, data, wrappedC)
	if err != nil || gotC.Password != "updated-password" {
		t.Fatalf("recipient C open failed: err=%v rec=%+v", err, gotC)
	}

	// 3. Revoke B by rotating the item key and re-encrypting for C only.
	itemKey2 := randomBytes(keyLen)
	rotated := &Record{Label: "Router", Username: "admin", Password: "post-revoke-password", URL: "https://router.local"}
	data2 := vA.sealPasswordData(pwID, rotated, itemKey2)
	wrappedC2, err := shareSeal(privC.PublicKey(), itemKey2, shareKeyAAD(vA.userID, pwID, 3))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := openSharedRecord(privB, vA.userID, pwID, 2, data2, wrappedB); err == nil {
		t.Fatal("revoked recipient B decrypted rotated record with old wrapped key")
	}
	gotC2, err := openSharedRecord(privC, vA.userID, pwID, 3, data2, wrappedC2)
	if err != nil || gotC2.Password != "post-revoke-password" {
		t.Fatalf("remaining recipient C failed after rotation: err=%v rec=%+v", err, gotC2)
	}
}

func shareHandler(a *App) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/passwords/{id}/shares", func(w http.ResponseWriter, r *http.Request) {
		a.handleCreateShare(w, r, &Session{UserID: 1, Username: "Alice"})
	})
	mux.HandleFunc("DELETE /api/passwords/{id}/shares/{username}", func(w http.ResponseWriter, r *http.Request) {
		a.handleRevokeShare(w, r, &Session{UserID: 1, Username: "Alice"})
	})
	return mux
}

func TestCreateShareEarlyRejections(t *testing.T) {
	const goodID = "11111111-1111-1111-1111-111111111111"
	tests := []struct {
		name         string
		id, ctype    string
		body         string
		busy, locked bool
		want         int
		msg          string
	}{
		{"bad id", "nope", "application/json", `{"username":"bob","password":"x"}`, false, false, 404, "Not found."},
		{"no content type", goodID, "", `{"username":"bob","password":"x"}`, false, false, 415, "Expected JSON."},
		{"bad json", goodID, "application/json", `{`, false, false, 400, "Invalid request."},
		{"empty username", goodID, "application/json", `{"username":"  ","password":"x"}`, false, false, 400, "Choose a user to share with."},
		{"empty password", goodID, "application/json", `{"username":"bob"}`, false, false, 400, "Password is required."},
		{"kdf busy", goodID, "application/json", `{"username":"bob","password":"x"}`, true, false, 429, "Busy, try again."},
		{"rate limited", goodID, "application/json", `{"username":"bob","password":"x"}`, false, true, 429, "Too many failed attempts. Try again in a few minutes."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := &App{limiter: newLimiter(maxFails, failWindow), kdf: make(sem, 1)}
			if tc.busy {
				a.kdf.tryAcquire()
			}
			if tc.locked {
				for i := 0; i < maxFails; i++ {
					a.limiter.fail("alice")
				}
			}
			req := httptest.NewRequest(http.MethodPost, "/api/passwords/"+tc.id+"/shares", strings.NewReader(tc.body))
			if tc.ctype != "" {
				req.Header.Set("Content-Type", tc.ctype)
			}
			rec := httptest.NewRecorder()
			shareHandler(a).ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status %d, want %d (%s)", rec.Code, tc.want, rec.Body)
			}
			if !strings.Contains(rec.Body.String(), tc.msg) {
				t.Fatalf("body %q lacks %q", rec.Body, tc.msg)
			}
		})
	}
}

func TestRevokeShareEarlyRejections(t *testing.T) {
	a := &App{}
	req := httptest.NewRequest(http.MethodDelete, "/api/passwords/not-a-uuid/shares/bob", nil)
	rec := httptest.NewRecorder()
	shareHandler(a).ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", rec.Code)
	}
}

func TestParseBackupWithSharedExtension(t *testing.T) {
	const raw = `{
		"version": 3,
		"encrypted": false,
		"folders": [{"id":"11111111-1111-1111-1111-111111111111","revision":"22222222-2222-2222-2222-222222222222","label":"Shared with me","parent":"00000000-0000-0000-0000-000000000000","edited":1700000000,"favorite":false}],
		"passwords": [{
			"id": "33333333-3333-3333-3333-333333333333",
			"revision": "44444444-4444-4444-4444-444444444444",
			"label": "Shared App",
			"username": "alice",
			"password": "secret-value",
			"notes": "",
			"url": "https://example.com",
			"customFields": [],
			"folder": "11111111-1111-1111-1111-111111111111",
			"edited": 1700000000,
			"favorite": false,
			"tags": [],
			"shared": {"owner": "alice", "sourceId": "55555555-5555-5555-5555-555555555555"}
		}],
		"tags": []
	}`
	b, err := parseBackup([]byte(raw))
	if err != nil {
		t.Fatalf("parseBackup failed: %v", err)
	}
	if len(b.Passwords) != 1 || b.Passwords[0].Shared == nil {
		t.Fatalf("expected 1 shared password, got %+v", b.Passwords)
	}
	if b.Passwords[0].Shared.Owner != "alice" || b.Passwords[0].Shared.SourceID != "55555555-5555-5555-5555-555555555555" {
		t.Fatalf("unexpected shared metadata: %+v", b.Passwords[0].Shared)
	}

	// Verify re-marshaling omits "shared" when nil (100% standard v3 JSON for owned passwords).
	owned := backupPassword{ID: "33333333-3333-3333-3333-333333333333", Label: "Mine"}
	enc, err := json.Marshal(owned)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(enc), `"shared"`) {
		t.Fatalf("owned backupPassword should omit shared field: %s", enc)
	}
}
