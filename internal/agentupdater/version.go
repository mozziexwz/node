package agentupdater

import (
	"errors"
	"strconv"
	"strings"
)

// MinUpgradeVersion is the lowest release that ships the agent-updater and
// executor in-place upgrade contract. Remote upgrades never target anything
// older than this floor.
const MinUpgradeVersion = "v2.20.0"

// Semver holds a canonical stable vMAJOR.MINOR.PATCH version.
type Semver struct {
	Major uint64
	Minor uint64
	Patch uint64
}

// ParseSemver strictly parses canonical stable tags of the form vMAJOR.MINOR.PATCH
// with no leading zeros, no prerelease suffix, and no build metadata.
func ParseSemver(raw string) (Semver, error) {
	if !strings.HasPrefix(raw, "v") {
		return Semver{}, errors.New("版本号必须以 v 开头")
	}
	parts := strings.Split(raw[1:], ".")
	if len(parts) != 3 {
		return Semver{}, errors.New("版本号必须为 vX.Y.Z 格式")
	}
	nums := make([]uint64, 3)
	for i, part := range parts {
		if len(part) == 0 || len(part) > 15 {
			return Semver{}, errors.New("版本号数字段无效")
		}
		if len(part) > 1 && part[0] == '0' {
			return Semver{}, errors.New("版本号数字不得包含前导零")
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return Semver{}, errors.New("版本号仅允许数字")
			}
		}
		v, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return Semver{}, errors.New("版本号超出范围")
		}
		nums[i] = v
	}
	return Semver{Major: nums[0], Minor: nums[1], Patch: nums[2]}, nil
}

// IsStableVersion reports whether raw is a canonical stable vX.Y.Z tag.
func IsStableVersion(raw string) bool {
	_, err := ParseSemver(raw)
	return err == nil
}

// CompareSemver returns -1 if a < b, 0 if a == b, or +1 if a > b.
func CompareSemver(a, b string) (int, error) {
	va, err := ParseSemver(a)
	if err != nil {
		return 0, err
	}
	vb, err := ParseSemver(b)
	if err != nil {
		return 0, err
	}
	switch {
	case va.Major != vb.Major:
		if va.Major < vb.Major {
			return -1, nil
		}
		return 1, nil
	case va.Minor != vb.Minor:
		if va.Minor < vb.Minor {
			return -1, nil
		}
		return 1, nil
	case va.Patch != vb.Patch:
		if va.Patch < vb.Patch {
			return -1, nil
		}
		return 1, nil
	default:
		return 0, nil
	}
}

// ValidRequestID checks a bounded ASCII identifier for upgrade requests.
func ValidRequestID(id string) bool {
	if len(id) < 8 || len(id) > 96 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}
