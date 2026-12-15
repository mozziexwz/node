package relayruntime

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

var managedOrigin = regexp.MustCompile(`^https://[A-Za-z0-9][A-Za-z0-9.-]*(:[0-9]{1,5})?$`)
var errManagedOrigin = errors.New("受管 Relay 地址或恢复身份不一致，请核对本机配置后重试原计划")

// The root client owns /etc. The DynamicUser service only commits its
// original private checkpoint. The plan hash joins the two retryable steps.
func recoveryOriginChange(env, dir string, p V2RecoveryPlan) (func(V2RecoveryResult) error, error) {
	old, next := strings.TrimRight(p.ExpectedServerURL, "/"), strings.TrimRight(p.ServerURL, "/")
	if !managedOrigin.MatchString(old) || !managedOrigin.MatchString(next) || !validV2ID(p.AgentID) || !validV2ID(p.PlanID) {
		return nil, errManagedOrigin
	}
	read := func() ([]byte, error) {
		if checkV2PrivatePath(env, false) != nil {
			return nil, errManagedOrigin
		}
		st, err := os.Lstat(env)
		if err != nil || st.Size() > 65536 || runtime.GOOS != "windows" && st.Mode().Perm() != 0600 {
			return nil, errManagedOrigin
		}
		return os.ReadFile(env)
	}
	raw, err := read()
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(raw), "\n")
	idx := -1
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "MSBOOST_SERVER_URL=") {
			if idx != -1 || line != "MSBOOST_SERVER_URL="+old && line != "MSBOOST_SERVER_URL="+next {
				return nil, errManagedOrigin
			}
			idx = i
		}
	}
	if idx < 0 {
		return nil, errManagedOrigin
	}
	planBytes, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256(planBytes)
	lines[idx] = "MSBOOST_SERVER_URL=" + next
	updated := []byte(strings.Join(lines, "\n"))
	return func(result V2RecoveryResult) error {
		if result.RecoveryID != p.RecoveryID || result.PlanID != p.PlanID || result.PlanSequence != p.PlanSequence {
			return errManagedOrigin
		}
		current, e := read()
		if e != nil {
			return e
		}
		if bytes.Equal(current, updated) {
			return nil
		}
		if !bytes.Equal(current, raw) {
			return errManagedOrigin
		}
		// Keep only the replaced value, never another copy of an enrollment secret.
		backup := filepath.Join(dir, "origin-"+hex.EncodeToString(hash[:])+".json")
		if err := writeV2PrivateJSON(backup, map[string]string{"agentId": p.AgentID, "old": old, "new": next}); err != nil {
			return err
		}
		parent := filepath.Dir(env)
		f, err := os.CreateTemp(parent, ".relay-origin-*")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		if err = f.Chmod(0600); err == nil {
			_, err = f.Write(updated)
		}
		if err == nil {
			err = f.Sync()
		}
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		if check, e := read(); e != nil || !bytes.Equal(check, raw) {
			return errManagedOrigin
		}
		if err = os.Rename(f.Name(), env); err != nil {
			return err
		}
		if runtime.GOOS != "windows" {
			d, e := os.Open(parent)
			if e != nil {
				return e
			}
			defer d.Close()
			if e = d.Sync(); e != nil {
				return e
			}
		}
		if check, e := read(); e != nil || !bytes.Equal(check, updated) {
			return errManagedOrigin
		}
		return nil
	}, nil
}
