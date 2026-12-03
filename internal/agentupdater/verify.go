package agentupdater

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	// SignaturePrefix marks canonical v1 release signatures covering version + SHA256SUMS.
	SignaturePrefix = "msboost-ed25519-v1"
	payloadHeader   = "msboost-release-v1\n"
)

// Compile-time constants overridable ONLY via -ldflags for release packaging
// or hermetic CI tests. Never read from environment variables or config files.
var (
	releaseBaseURL = "https://github.com/mozziexwz/node/releases/download"
	// releasePublicKeysHex holds comma-separated 64-hex Ed25519 public keys
	// (primary + optional rotation key) trusted for Release SHA256SUMS.sig.
	releasePublicKeysHex = "d662aca98ead62081b37937d8f8100536b9323a4e51c0dad42e3e5d0bfff45d9"
)

// ReleaseBaseURL returns the pinned download origin compiled into the binary.
func ReleaseBaseURL() string {
	return strings.TrimRight(releaseBaseURL, "/")
}

// ParsePublicKeysHex parses a comma-separated list of 64-character hex Ed25519
// public keys. Empty input yields nil with no error.
func ParsePublicKeysHex(raw string) ([]ed25519.PublicKey, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var keys []ed25519.PublicKey
	for _, entry := range strings.Split(trimmed, ",") {
		h := strings.TrimSpace(entry)
		if h == "" {
			continue
		}
		b, err := hex.DecodeString(h)
		if err != nil || len(b) != ed25519.PublicKeySize {
			return nil, errors.New("内置 Ed25519 发布公钥格式无效")
		}
		keys = append(keys, ed25519.PublicKey(b))
	}
	return keys, nil
}

// ReleasePublicKeys returns the compiled-in Ed25519 release verification keys.
func ReleasePublicKeys() ([]ed25519.PublicKey, error) {
	return ParsePublicKeysHex(releasePublicKeysHex)
}

// SigningPayload returns the canonical byte slice signed by the release key.
// Binding the version tag to SHA256SUMS prevents cross-version signature replay.
func SigningPayload(version string, sha256sums []byte) ([]byte, error) {
	if _, err := ParseSemver(version); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteString(payloadHeader)
	buf.WriteString("version=")
	buf.WriteString(version)
	buf.WriteByte('\n')
	buf.Write(sha256sums)
	return buf.Bytes(), nil
}

// SignRelease produces the canonical SHA256SUMS.sig content for version + sha256sums.
func SignRelease(priv ed25519.PrivateKey, version string, sha256sums []byte) ([]byte, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, errors.New("Ed25519 私钥长度无效")
	}
	payload, err := SigningPayload(version, sha256sums)
	if err != nil {
		return nil, err
	}
	sig := ed25519.Sign(priv, payload)
	return []byte(SignaturePrefix + " " + hex.EncodeToString(sig) + "\n"), nil
}

// VerifyReleaseSignature checks sigRaw against version + sha256sums using any
// trusted key in keys. Fails closed if keys is empty or signature is malformed.
func VerifyReleaseSignature(keys []ed25519.PublicKey, version string, sha256sums, sigRaw []byte) error {
	if len(keys) == 0 {
		return errors.New("未内置发布验签公钥，拒绝执行自动升级")
	}
	payload, err := SigningPayload(version, sha256sums)
	if err != nil {
		return err
	}
	fields := strings.Fields(strings.TrimSpace(string(sigRaw)))
	if len(fields) != 2 || fields[0] != SignaturePrefix {
		return errors.New("发布签名文件格式无效")
	}
	sig, err := hex.DecodeString(fields[1])
	if err != nil || len(sig) != ed25519.SignatureSize {
		return errors.New("发布签名编码或长度无效")
	}
	for _, key := range keys {
		if len(key) == ed25519.PublicKeySize && ed25519.Verify(key, payload, sig) {
			return nil
		}
	}
	return errors.New("发布签名验证失败，安装包未通过发布者身份校验")
}

// ParseSHA256SUMS parses standard sha256sum output into filename -> lowercase hex digest.
// Rejects duplicate filenames or malformed hashes.
func ParseSHA256SUMS(raw []byte) (map[string]string, error) {
	out := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, errors.New("SHA256SUMS 行格式无效")
		}
		digest := strings.ToLower(fields[0])
		if len(digest) != 64 {
			return nil, errors.New("SHA256SUMS 摘要长度无效")
		}
		if _, err := hex.DecodeString(digest); err != nil {
			return nil, errors.New("SHA256SUMS 摘要含非法字符")
		}
		name := strings.TrimPrefix(fields[1], "*")
		if name == "" || strings.Contains(name, "/") || strings.Contains(name, "\\") || strings.Contains(name, "..") {
			return nil, errors.New("SHA256SUMS 文件名非法")
		}
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("SHA256SUMS 含重复条目: %s", name)
		}
		out[name] = digest
	}
	if len(out) == 0 {
		return nil, errors.New("SHA256SUMS 为空")
	}
	return out, nil
}

// FileSHA256 computes the lowercase hex SHA-256 digest of path.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// SelfTest validates that the updater binary has sound semver/signature logic
// and (for stable release builds) valid compiled-in Ed25519 verification keys.
func SelfTest(buildVersion string) error {
	if _, err := ParseSemver(MinUpgradeVersion); err != nil {
		return err
	}
	keys, err := ReleasePublicKeys()
	if err != nil {
		return err
	}
	if IsStableVersion(buildVersion) && len(keys) == 0 {
		return errors.New("正式版本缺少内置 Ed25519 发布验签公钥")
	}
	return nil
}
