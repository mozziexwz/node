package control

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestSMTPCredentialBindingRejectsTargetChangeAndMismatchedDelivery(t *testing.T) {
	a, h := identityFixture(t, true)
	cookie, csrf := identityLoginAdmin(t, h)

	var mailCalls atomic.Int32
	var lastSecret string
	a.mailSender = func(_ context.Context, _ SMTPConfig, secret, _ string, _ EmailMessage) error {
		mailCalls.Add(1)
		lastSecret = secret
		return nil
	}

	base := map[string]any{
		"host":       "smtp.example.com",
		"port":       465,
		"sender":     "sender@example.com",
		"name":       "MSBOOST",
		"encryption": "tls",
		"secret":     "smtp-secret-one",
	}
	saveRec := identityRequest(h, "PUT", "/api/admin/settings", map[string]any{"smtp": true, "smtpConfig": base}, cookie, csrf)
	identityResponse(t, saveRec, 200)
	if strings.Contains(saveRec.Body.String(), "smtp-secret-one") || strings.Contains(saveRec.Body.String(), "secretBinding") {
		t.Fatalf("settings save leaked secret or binding: %s", saveRec.Body.String())
	}

	identityResponse(t, identityRequest(h, "POST", "/api/admin/smtp/test", map[string]any{}, cookie, csrf), 200)
	if mailCalls.Load() != 1 || lastSecret != "smtp-secret-one" {
		t.Fatalf("expected 1 test delivery with initial secret, got calls=%d", mailCalls.Load())
	}

	adminGet := identityRequest(h, "GET", "/api/admin/settings", nil, cookie, "")
	identityResponse(t, adminGet, 200)
	if strings.Contains(adminGet.Body.String(), "smtp-secret-one") || strings.Contains(adminGet.Body.String(), "secretBinding") {
		t.Fatalf("GET /api/admin/settings leaked secret or binding: %s", adminGet.Body.String())
	}

	// Changing only display Name reuses the saved credential without error.
	nameOnly := map[string]any{
		"host":       "smtp.example.com",
		"port":       465,
		"sender":     "sender@example.com",
		"name":       "MSBOOST Renamed",
		"encryption": "tls",
		"secret":     "",
	}
	identityResponse(t, identityRequest(h, "PUT", "/api/admin/settings", map[string]any{"smtpConfig": nameOnly}, cookie, csrf), 200)
	identityResponse(t, identityRequest(h, "POST", "/api/admin/smtp/test", map[string]any{}, cookie, csrf), 200)
	if mailCalls.Load() != 2 || lastSecret != "smtp-secret-one" {
		t.Fatalf("expected reused secret after display name change, got calls=%d", mailCalls.Load())
	}

	// Changing any target/credential identity field without re-entering secret
	// must be rejected on both settings save and SMTP test without calling transport.
	cases := []struct {
		name  string
		patch map[string]any
	}{
		{"host", map[string]any{"host": "other.example.com"}},
		{"port", map[string]any{"port": 587}},
		{"encryption", map[string]any{"encryption": "starttls"}},
		{"username", map[string]any{"username": "other-login@example.com"}},
		{"sender_effective_login", map[string]any{"sender": "different-login@example.com"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := map[string]any{
				"host":       "smtp.example.com",
				"port":       465,
				"sender":     "sender@example.com",
				"name":       "MSBOOST Renamed",
				"encryption": "tls",
				"secret":     "",
			}
			for k, v := range tc.patch {
				cfg[k] = v
			}
			a.rateMu.Lock()
			clear(a.rates)
			a.rateMu.Unlock()
			beforeCalls := mailCalls.Load()
			identityResponse(t, identityRequest(h, "PUT", "/api/admin/settings", map[string]any{"smtpConfig": cfg}, cookie, csrf), 400)
			identityResponse(t, identityRequest(h, "POST", "/api/admin/smtp/test", map[string]any{"smtpConfig": cfg}, cookie, csrf), 400)
			if mailCalls.Load() != beforeCalls {
				t.Fatalf("mailSender was called for rejected target change (%s)", tc.name)
			}
		})
	}

	// Re-supplying a new secret updates target, resets TestedAt, and succeeds.
	updated := map[string]any{
		"host":       "other.example.com",
		"port":       465,
		"sender":     "sender@example.com",
		"name":       "MSBOOST Renamed",
		"encryption": "tls",
		"secret":     "smtp-secret-two",
	}
	identityResponse(t, identityRequest(h, "PUT", "/api/admin/settings", map[string]any{"smtpConfig": updated}, cookie, csrf), 200)
	var savedCfg SMTPConfig
	if err := a.Store.View(func(s *State) error {
		var err error
		savedCfg, err = getSMTP(s)
		if err != nil {
			return err
		}
		if savedCfg.TestedAt != 0 || smtpReady(s) {
			t.Fatal("target/secret change did not invalidate previous SMTP test")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	identityResponse(t, identityRequest(h, "POST", "/api/admin/smtp/test", map[string]any{}, cookie, csrf), 200)
	if lastSecret != "smtp-secret-two" {
		t.Fatalf("expected updated secret on test delivery, got %q", lastSecret)
	}

	// Direct delivery rejects a SecretBinding mismatch before calling mailSender.
	beforeMismatchCalls := mailCalls.Load()
	tampered := savedCfg
	tampered.Host = "evil.example.com"
	err := a.sendAccountEmail(context.Background(), tampered, "", "99999999@qq.com", "smtp_test", EmailData{EventAtLabel: "now"})
	if err == nil {
		t.Fatal("expected delivery failure on SMTP SecretBinding mismatch")
	}
	var stageErr *mailStageError
	if !errors.As(err, &stageErr) || stageErr.category != "credential_binding_mismatch" {
		t.Fatalf("expected credential_binding_mismatch stage error, got %v", err)
	}
	if mailCalls.Load() != beforeMismatchCalls {
		t.Fatal("mailSender was called despite SMTP SecretBinding mismatch")
	}
}

func TestBackupTargetCredentialBindingRejectsTargetChangeAndMismatchedUpload(t *testing.T) {
	a, identity := identityFixture(t, true)
	cookie, csrf := identityLoginAdmin(t, identity)
	mux := http.NewServeMux()
	b := NewBackupService(a)
	var dialCalls atomic.Int32
	b.dialContext = func(context.Context, string, string) (net.Conn, error) {
		dialCalls.Add(1)
		return nil, errors.New("fake dial refused")
	}
	b.Register(mux)
	h := a.Authenticate(mux)

	key1, signer1 := backupTestKey(t)
	_, signer2 := backupTestKey(t)
	fp1 := ssh.FingerprintSHA256(signer1.PublicKey())
	fp2 := ssh.FingerprintSHA256(signer2.PublicKey())

	createInput := BackupTarget{
		Name:        "Primary SFTP",
		Host:        "8.8.8.8",
		Port:        22,
		User:        "backup",
		Path:        "/srv/backup-a",
		Fingerprint: fp1,
		AuthMode:    "password",
		Password:    "sftp-secret-1",
		Enabled:     true,
	}
	created := identityResponse(t, identityRequest(h, "POST", "/api/admin/backup-targets", createInput, cookie, csrf), 200)
	if _, ok := created["credentialBinding"]; ok {
		t.Fatalf("credentialBinding leaked in POST response: %v", created)
	}
	assertBackupRedacted(t, created)
	id := created["id"].(string)

	// Mark passed so we can distinguish Name reuse vs Path invalidation.
	if err := a.Store.Update(func(s *State) error {
		doc, ok := LoadDoc[BackupTarget](s, "backup_targets", id)
		if !ok {
			return errors.New("missing target")
		}
		doc.TestedAt = time.Now().UnixMilli()
		doc.TestStatus = "passed"
		return SaveDoc(s, "backup_targets", id, doc)
	}); err != nil {
		t.Fatal(err)
	}
	before := backupStoredTarget(t, a, id)

	// Renaming target reuses sealed password AND keeps TestedAt/TestStatus.
	nameEdit := before
	nameEdit.Password = ""
	nameEdit.SealedPassword = ""
	nameEdit.CredentialBinding = ""
	nameEdit.Name = "Renamed SFTP"
	identityResponse(t, identityRequest(h, "PUT", "/api/admin/backup-targets/"+id, nameEdit, cookie, csrf), 200)
	afterName := backupStoredTarget(t, a, id)
	if afterName.SealedPassword != before.SealedPassword || afterName.TestStatus != "passed" || afterName.TestedAt == 0 {
		t.Fatalf("Name edit did not preserve credential & test status: %+v", afterName)
	}

	// Changing directory Path reuses sealed password, while resetting TestStatus.
	pathEdit := afterName
	pathEdit.Password = ""
	pathEdit.SealedPassword = ""
	pathEdit.CredentialBinding = ""
	pathEdit.Path = "/srv/backup-b"
	identityResponse(t, identityRequest(h, "PUT", "/api/admin/backup-targets/"+id, pathEdit, cookie, csrf), 200)
	afterPath := backupStoredTarget(t, a, id)
	if afterPath.SealedPassword != before.SealedPassword || afterPath.TestStatus != "untested" || afterPath.TestedAt != 0 {
		t.Fatalf("Path edit should reuse credential and reset test status: %+v", afterPath)
	}

	// Changing Host, Port, User, Fingerprint, or AuthMode with empty credential fails 400.
	mutations := []struct {
		name   string
		mutate func(*BackupTarget)
	}{
		{"host", func(v *BackupTarget) { v.Host = "8.8.4.4" }},
		{"port", func(v *BackupTarget) { v.Port = 2222 }},
		{"user", func(v *BackupTarget) { v.User = "otheruser" }},
		{"fingerprint", func(v *BackupTarget) { v.Fingerprint = fp2 }},
		{"authMode", func(v *BackupTarget) { v.AuthMode = "private_key" }},
	}
	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			reqTarget := afterPath
			reqTarget.Password = ""
			reqTarget.PrivateKey = ""
			reqTarget.SealedPassword = ""
			reqTarget.SealedKey = ""
			reqTarget.CredentialBinding = ""
			tc.mutate(&reqTarget)
			identityResponse(t, identityRequest(h, "PUT", "/api/admin/backup-targets/"+id, reqTarget, cookie, csrf), 400)
			if backupStoredTarget(t, a, id).SealedPassword != afterPath.SealedPassword {
				t.Fatalf("rejected %s mutation altered stored credential", tc.name)
			}
		})
	}

	// Supplying new private key when changing host/authMode succeeds and binds cleanly.
	withNewCred := afterPath
	withNewCred.Host = "8.8.4.4"
	withNewCred.AuthMode = "private_key"
	withNewCred.Password = ""
	withNewCred.PrivateKey = key1
	withNewCred.SealedPassword = ""
	withNewCred.SealedKey = ""
	withNewCred.CredentialBinding = ""
	putResp := identityResponse(t, identityRequest(h, "PUT", "/api/admin/backup-targets/"+id, withNewCred, cookie, csrf), 200)
	if _, ok := putResp["credentialBinding"]; ok {
		t.Fatalf("credentialBinding leaked in PUT response: %v", putResp)
	}
	assertBackupRedacted(t, putResp)

	// Runtime uploadTarget rejects a mismatched CredentialBinding BEFORE opening secret or dialing SSH.
	storedKeyTarget := backupStoredTarget(t, a, id)
	tampered := storedKeyTarget
	tampered.Host = "1.1.1.1"
	if err := b.uploadTarget(context.Background(), tampered, ID(), []byte("payload"), true); err == nil {
		t.Fatal("expected uploadTarget to reject mismatched CredentialBinding")
	}
	if dialCalls.Load() != 0 {
		t.Fatalf("dialContext was called %d times despite CredentialBinding mismatch", dialCalls.Load())
	}

	// Listed targets must never expose credentialBinding or sealed secrets.
	listed := identityResponse(t, identityRequest(h, "GET", "/api/admin/backup-targets", nil, cookie, ""), 200)
	rawList, _ := json.Marshal(listed)
	if strings.Contains(string(rawList), "credentialBinding") {
		t.Fatalf("targets list leaked credentialBinding: %s", string(rawList))
	}
}
