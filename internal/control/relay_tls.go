package control

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"time"

	"github.com/mozziexwz/node/internal/relayruntime"
)

// relayTLSServerName is the name a segment's TLS identity is issued for: its
// node and the v2 identity it runs as.
func relayTLSServerName(agentID, ruleID string) string {
	return agentID + "." + ruleID + ".msboost.invalid"
}

// relayTLSPinnedServerName returns the expected TLS ServerName for seg's
// certificate. It requires the canonical v2 identity name, while remaining
// compatible with historical migrated certificates issued under the business
// rule ID before DeployID rotation was fixed.
func relayTLSPinnedServerName(seg RelaySegment, businessRuleID string) (string, error) {
	canonical := relayTLSServerName(seg.AgentID, seg.effectiveRuleID(businessRuleID))
	block, _ := pem.Decode([]byte(seg.Runtime.TLSCertificate))
	if block == nil {
		return "", errors.New("节点 TLS 证书缺失或格式无效，请先执行受控证书轮换")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", errors.New("节点 TLS 证书格式无效，请先执行受控证书轮换")
	}
	if cert.VerifyHostname(canonical) == nil {
		return canonical, nil
	}
	if seg.DeployID != "" {
		legacy := relayTLSServerName(seg.AgentID, businessRuleID)
		if cert.VerifyHostname(legacy) == nil {
			return legacy, nil
		}
	}
	return "", errors.New("节点 TLS 证书名称与受管身份不匹配，请先执行受控证书轮换")
}

// relayRecomputeTLSExpiresAt returns the earliest expiry among active TLS
// segments, or 0 when the active chain uses no TLS segments.
func relayRecomputeTLSExpiresAt(segments []RelaySegment) int64 {
	var earliest int64
	// segments: active-only (only the running topology determines active TLS expiry)
	for _, seg := range segments {
		if seg.Runtime.Protocol != "tls" || seg.Runtime.TLSCertificate == "" {
			continue
		}
		block, _ := pem.Decode([]byte(seg.Runtime.TLSCertificate))
		if block == nil {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			continue
		}
		exp := cert.NotAfter.UnixMilli()
		if earliest == 0 || exp < earliest {
			earliest = exp
		}
	}
	return earliest
}

// relayIssueSegmentTLS gives a segment a new TLS identity under the v2
// identity it runs as, the private key sealed. It returns the expiry.
func (a *App) relayIssueSegmentTLS(seg *RelaySegment, ruleID string) (int64, error) {
	expires := time.Now().Add(365 * 24 * time.Hour)
	cert, key, err := relayruntime.NewTLSIdentity(relayTLSServerName(seg.AgentID, ruleID), expires)
	if err != nil {
		return 0, err
	}
	sealed, err := a.Seal([]byte(key))
	if err != nil {
		return 0, err
	}
	seg.Runtime.TLSCertificate, seg.SealedTLSKey, seg.Runtime.TLSPrivateKey = cert, sealed, ""
	return expires.UnixMilli(), nil
}

func (a *App) configureRelayTLS(rule *UserRule, stages []RouteStage, _ int64) error {
	certificates := map[string]relayruntime.TLSClient{}
	expires := time.Now().Add(365 * 24 * time.Hour)
	rule.TLSExpiresAt = 0
	// segments: active-only (issues identities for the running topology being built or rotated)
	for i := range rule.Segments {
		seg := &rule.Segments[i]
		seg.Runtime.TargetTLS = nil
		if seg.Runtime.Protocol != "tls" {
			continue
		}
		name := relayTLSServerName(seg.AgentID, seg.effectiveRuleID(rule.ID))
		cert, key, err := relayruntime.NewTLSIdentity(name, expires)
		if err != nil {
			return err
		}
		sealed, err := a.Seal([]byte(key))
		if err != nil {
			return err
		}
		seg.Runtime.TLSCertificate, seg.SealedTLSKey = cert, sealed
		seg.Runtime.TLSPrivateKey = ""
		rule.TLSExpiresAt = expires.UnixMilli()
		certificates[seg.AgentID] = relayruntime.TLSClient{CA: cert, ServerName: name}
	}
	for i, stage := range stages {
		if i+1 == len(stages) || stages[i+1].Protocol != "tls" {
			continue
		}
		for _, id := range stage.AgentIDs {
			// segments: active-only (pins the running downstream's identities)
			for j := range rule.Segments {
				seg := &rule.Segments[j]
				if seg.AgentID != id {
					continue
				}
				for _, nextID := range stages[i+1].AgentIDs {
					seg.Runtime.TargetTLS = append(seg.Runtime.TargetTLS, certificates[nextID])
				}
			}
		}
	}
	return nil
}
