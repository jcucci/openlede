package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/auth"
	"github.com/jcucci/openlede/internal/store"
)

func fastCLIHash(pw string) (string, error) {
	return auth.HashPasswordWithParams(pw, auth.Argon2Params{
		Memory:      8 * 1024,
		Iterations:  1,
		Parallelism: 1,
		SaltLength:  16,
		KeyLength:   32,
	})
}

func TestCLIUserCommandsEndToEnd(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 1. user add with stdin password hashes via Argon2id and never prints password or hash.
	var addOut bytes.Buffer
	if err := runUserAdd(ctx, st, strings.NewReader("family-secret-1\n"), &addOut, userAddOptions{
		Username:      "Alice",
		DisplayName:   "Alice Reader",
		Email:         "alice@home.arpa",
		Role:          store.UserRoleAdmin,
		Timezone:      "America/New_York",
		PasswordStdin: true,
		HashFunc:      fastCLIHash,
	}); err != nil {
		t.Fatalf("runUserAdd(alice): %v", err)
	}
	if strings.Contains(addOut.String(), "family-secret-1") || strings.Contains(addOut.String(), "$argon2id$") {
		t.Fatalf("user add output must never contain password or hash: %q", addOut.String())
	}

	alice, hash1, err := st.GetUserAuthBySubject(ctx, "alice")
	if err != nil || alice == nil || !alice.HasPassword || !strings.HasPrefix(hash1, "$argon2id$v=19$") {
		t.Fatalf("expected Argon2id PHC hash stored for alice, got user=%+v hash=%q err=%v", alice, hash1, err)
	}
	if ok, err := auth.VerifyPassword("family-secret-1", hash1); err != nil || !ok {
		t.Fatalf("expected stored hash to verify password, got ok=%v err=%v", ok, err)
	}

	// Add a proxy-only member with -no-password.
	var proxyOut bytes.Buffer
	if err := runUserAdd(ctx, st, nil, &proxyOut, userAddOptions{
		Username:    "bob@tailnet.example",
		DisplayName: "Bob Tailscale",
		Role:        store.UserRoleMember,
		NoPassword:  true,
	}); err != nil {
		t.Fatalf("runUserAdd(bob no-password): %v", err)
	}
	bob, bobHash, err := st.GetUserAuthBySubject(ctx, "bob@tailnet.example")
	if err != nil || bob == nil || bob.HasPassword || bobHash != "" {
		t.Fatalf("expected no-password bob user, got (%+v, %q, %v)", bob, bobHash, err)
	}

	// Short password rejected.
	if err := runUserAdd(ctx, st, strings.NewReader("short\n"), &bytes.Buffer{}, userAddOptions{
		Username:      "charlie",
		PasswordStdin: true,
		HashFunc:      fastCLIHash,
	}); !errors.Is(err, auth.ErrInvalidPassword) {
		t.Fatalf("expected ErrInvalidPassword for short password, got %v", err)
	}

	// 2. user list shows all users without leaking hashes.
	var listOut bytes.Buffer
	if err := runUserList(ctx, st, &listOut); err != nil {
		t.Fatalf("runUserList: %v", err)
	}
	listText := listOut.String()
	for _, want := range []string{"local", "alice", "Alice Reader", "password-set", "bob@tailnet.example", "no-password"} {
		if !strings.Contains(listText, want) {
			t.Errorf("user list output missing %q:\n%s", want, listText)
		}
	}
	if strings.Contains(listText, "$argon2id$") {
		t.Fatalf("user list must never print password hashes")
	}

	// 3. user passwd updates hash with a fresh salt and revokes existing sessions.
	if _, err := st.CreateSession(ctx, store.Session{
		UserID:    alice.ID,
		TokenHash: "alice-session-hash-1",
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	var pwOut bytes.Buffer
	if err := runUserPasswdWithHasher(ctx, st, strings.NewReader("brand-new-pass-2\n"), &pwOut, "alice", "", true, fastCLIHash); err != nil {
		t.Fatalf("runUserPasswd: %v", err)
	}
	_, hash2, err := st.GetUserAuthBySubject(ctx, "alice")
	if err != nil || hash2 == hash1 {
		t.Fatalf("expected new salted hash after passwd, got err=%v", err)
	}
	if ok, _ := auth.VerifyPassword("brand-new-pass-2", hash2); !ok {
		t.Fatalf("expected new password to verify")
	}
	if ok, _ := auth.VerifyPassword("family-secret-1", hash2); ok {
		t.Fatalf("expected old password to be rejected")
	}
	if sess, _ := st.GetSessionByTokenHash(ctx, "alice-session-hash-1"); sess != nil {
		t.Fatalf("expected existing sessions revoked after user passwd")
	}

	// 4. user disable blocks disabling last enabled password admin (alice), succeeds for member (bob) and revokes sessions.
	if err := runUserSetEnabled(ctx, st, &bytes.Buffer{}, "alice", false); !errors.Is(err, store.ErrLastAdmin) {
		t.Fatalf("expected ErrLastAdmin disabling sole password admin alice, got %v", err)
	}

	if _, err := st.CreateSession(ctx, store.Session{
		UserID:    bob.ID,
		TokenHash: "bob-session-hash-1",
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	var disOut bytes.Buffer
	if err := runUserSetEnabled(ctx, st, &disOut, "bob@tailnet.example", false); err != nil {
		t.Fatalf("runUserSetEnabled(disable bob): %v", err)
	}
	bobAfter, _ := st.GetUser(ctx, bob.ID)
	if bobAfter == nil || bobAfter.Enabled {
		t.Fatalf("expected bob disabled, got %+v", bobAfter)
	}
	if sess, _ := st.GetSessionByTokenHash(ctx, "bob-session-hash-1"); sess != nil {
		t.Fatalf("expected bob's session revoked on disable")
	}

	// Re-enable bob.
	if err := runUserSetEnabled(ctx, st, &bytes.Buffer{}, "bob@tailnet.example", true); err != nil {
		t.Fatalf("runUserSetEnabled(enable bob): %v", err)
	}
	bobReenabled, _ := st.GetUser(ctx, bob.ID)
	if bobReenabled == nil || !bobReenabled.Enabled {
		t.Fatalf("expected bob re-enabled, got %+v", bobReenabled)
	}
}
