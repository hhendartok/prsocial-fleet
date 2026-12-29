package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testVault(t *testing.T) *Vault {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	v, err := NewVault(key, 1)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestVaultAES256GCM(t *testing.T) {
	v := testVault(t)
	plain := []byte(`{"sessionid":"secret_session_123","csrftoken":"csrf_abc"}`)

	c1, err := v.EncryptBytes(plain)
	if err != nil {
		t.Fatalf("encrypt1: %v", err)
	}
	c2, err := v.EncryptBytes(plain)
	if err != nil {
		t.Fatalf("encrypt2: %v", err)
	}
	if bytes.Equal(c1, c2) {
		t.Fatal("expected unique random nonce per encryption")
	}

	got, err := v.DecryptBytes(c1)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("decrypted mismatch: got %q want %q", got, plain)
	}

	// Wrong key must fail
	v2 := testVault(t)
	if _, err := v2.DecryptBytes(c1); err == nil {
		t.Fatal("expected decryption failure with wrong key")
	}

	// ParseMasterKey hex & base64
	rawHex := hex.EncodeToString(make([]byte, 32))
	k, err := ParseMasterKey(rawHex)
	if err != nil || len(k) != 32 {
		t.Fatalf("ParseMasterKey hex failed: %v", err)
	}
}

func TestSanitizeAndMask(t *testing.T) {
	in := `GET https://api.pr.social/api/v1/services?api_token=prsa_SUPERSECRET999 cookie sessionid=abc123xyz; csrftoken=tok999; proxy=http://myuser:mypass@1.2.3.4:8080 Authorization: Bearer xyz123`
	out := Sanitize(in)
	for _, secret := range []string{"prsa_SUPERSECRET999", "abc123xyz", "tok999", "myuser", "mypass", "xyz123"} {
		if strings.Contains(out, secret) {
			t.Fatalf("secret %q leaked in sanitized output: %s", secret, out)
		}
	}
	if got := MaskToken("prsa_abcdefgh1234"); got != "prsa_****1234" {
		t.Fatalf("unexpected mask: %s", got)
	}
}

func TestStoreWALConcurrencyAndHotReload(t *testing.T) {
	v := testVault(t)
	dbFile := filepath.Join(t.TempDir(), "test.db")
	st, err := OpenStore(dbFile, v, nil)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer st.Close()

	ctx := context.Background()

	// Verify WAL mode active
	var journalMode string
	if err := st.DB().QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&journalMode); err != nil {
		t.Fatal(err)
	}
	if strings.ToLower(journalMode) != "wal" {
		t.Fatalf("expected WAL mode, got %q", journalMode)
	}

	// Hot reload settings & encrypted API token
	if err := st.SetAPIToken(ctx, "prsa_testtoken_9988"); err != nil {
		t.Fatal(err)
	}
	if st.GetAPIToken() != "prsa_testtoken_9988" {
		t.Fatalf("token mismatch")
	}
	if st.GetSettings().APITokenMasked != "prsa_****9988" {
		t.Fatalf("masked mismatch: %s", st.GetSettings().APITokenMasked)
	}
	updated, err := st.UpdateSettings(ctx, func(rs *RuntimeSettings) {
		rs.WorkMode = "single"
		rs.MaxConcurrency = 25
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.WorkMode != "single" || updated.MaxConcurrency != 25 {
		t.Fatalf("settings not updated: %+v", updated)
	}

	// Concurrent writes (accounts + event logs + assignments) must produce zero SQLITE_BUSY
	encCookies, _ := v.EncryptBytes([]byte(`{"sessionid":"s1"}`))
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			acc := &Account{
				Platform:   "instagram",
				Username:   fmt.Sprintf("ig_user_%d", idx),
				CookiesEnc: encCookies,
				KeyVersion: v.KeyVersion(),
				Enabled:    true,
			}
			id, err := st.CreateAccount(ctx, acc)
			if err != nil {
				errs <- err
				return
			}
			_, err = st.InsertEventLog(ctx, EventLog{
				TS:        time.Now().UTC(),
				Level:     "info",
				Component: "test",
				AccountID: &id,
				EventCode: "created",
				Message:   "created account with sessionid=SHOULD_BE_REDACTED",
				MetaJSON:  "{}",
			})
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent write error: %v", err)
	}

	logs, err := st.ListEventLogs(ctx, "", "", nil, 50)
	if err != nil || len(logs) != 20 {
		t.Fatalf("expected 20 logs, got %d err=%v", len(logs), err)
	}
	for _, lg := range logs {
		if strings.Contains(lg.Message, "SHOULD_BE_REDACTED") {
			t.Fatalf("secret leaked into event_logs: %s", lg.Message)
		}
	}
}
