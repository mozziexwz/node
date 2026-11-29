package control

import (
	"context"
	"log"
	"time"
)

// The generic hourly cleanup touches only email_challenges. Every other
// collection follows its own lifecycle: relay command history and retired
// instances back late-ACK handling and retirement proofs, task records back
// idempotent retries and one-time cleanup proofs, and financial collections
// back offline references and pending refunds.
const emailChallengeGrace = time.Hour

func (a *App) StartHousekeeping(ctx context.Context) {
	go func() {
		// Move older inline attachment bodies out of the state row, and take
		// the first capacity estimate for the overview.
		a.migrateAllAttachments(ctx)
		a.refreshCapacity(ctx)
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if err := a.cleanupEmailChallenges(now); err != nil {
					log.Printf("email challenge cleanup deferred: %v", err)
				}
				a.migrateAllAttachments(ctx)
				a.refreshCapacity(ctx)
			}
		}
	}()
}

// cleanupEmailChallenges deletes challenges that expired over an hour ago;
// a still-valid code is never removed.
func (a *App) cleanupEmailChallenges(now time.Time) error {
	cutoff := now.Add(-emailChallengeGrace).UnixMilli()
	return a.Store.Update(func(s *State) error {
		for key := range s.Docs["email_challenges"] {
			if c, ok := LoadDoc[emailChallenge](s, "email_challenges", key); ok && c.ExpiresAt < cutoff {
				DeleteDoc(s, "email_challenges", key)
			}
		}
		return nil
	})
}
