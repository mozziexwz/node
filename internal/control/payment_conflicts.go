package control

import (
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// A payment_conflicts record keeps a verified payment that cannot be bound
// to an order: the order is missing (an older backup was restored), belongs
// to another channel, the amount or currency differs, or the trade number is
// reused or conflicts with the one already recorded. The callback commits
// the record and answers success, so the money is tracked here instead of
// vanishing into gateway retries. Records never modify orders, ledgers or
// payment_trades. This is a financial collection: it is never part of the
// safe web restore and is kept like orders.
type PaymentConflict struct {
	ID              string `json:"id"`
	ChannelID       string `json:"channelId"`
	TradeNo         string `json:"tradeNo"`
	OutTradeNo      string `json:"outTradeNo"`
	Truncated       bool   `json:"truncated,omitempty"`
	AmountCents     int64  `json:"amountCents"`
	Currency        string `json:"currency"`
	Reason          string `json:"reason"`
	State           string `json:"state"`
	FirstSeenAt     int64  `json:"firstSeenAt"`
	LastSeenAt      int64  `json:"lastSeenAt"`
	Count           int64  `json:"count"`
	ResolvedAt      int64  `json:"resolvedAt,omitempty"`
	ResolvedBy      string `json:"resolvedBy,omitempty"`
	ResolutionNote  string `json:"resolutionNote,omitempty"`
	RefundReference string `json:"refundReference,omitempty"`
}

const paymentConflictFieldBytes = 128

var paymentConflictReasons = map[string]bool{"order_missing": true, "channel_mismatch": true, "amount_mismatch": true, "currency_mismatch": true, "trade_reused": true, "trade_mismatch": true}

var paymentConflictIDPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// paymentConflictID hashes the complete external trade number, so two long
// numbers that differ only after the stored prefix stay separate records and
// characters such as "/" or "%" never reach the URL.
func paymentConflictID(channelID, tradeNo string) string {
	return commerceHash(channelID + ":" + tradeNo)
}

// truncateBytes keeps at most n bytes without splitting a UTF-8 sequence.
func truncateBytes(v string, n int) (string, bool) {
	if len(v) <= n {
		return v, false
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(v[cut]) {
		cut--
	}
	return v[:cut], true
}

// recordPaymentConflict inserts the first sighting or counts a repeat. A
// repeat never rewrites the first-seen fields and never reopens a resolved
// record. Over-long identifiers are truncated, never rejected.
func recordPaymentConflict(s *State, channelID, tradeNo, outTradeNo string, amount int64, currency, reason string, now int64) error {
	id := paymentConflictID(channelID, tradeNo)
	if existing, ok := LoadDoc[PaymentConflict](s, "payment_conflicts", id); ok {
		existing.Count++
		existing.LastSeenAt = now
		return SaveDoc(s, "payment_conflicts", id, existing)
	}
	storedTrade, cutTrade := truncateBytes(tradeNo, paymentConflictFieldBytes)
	storedOut, cutOut := truncateBytes(outTradeNo, paymentConflictFieldBytes)
	storedCurrency, _ := truncateBytes(currency, 16)
	if storedCurrency == "" {
		storedCurrency = "CNY"
	}
	return SaveDoc(s, "payment_conflicts", id, PaymentConflict{ID: id, ChannelID: channelID, TradeNo: storedTrade, OutTradeNo: storedOut, Truncated: cutTrade || cutOut, AmountCents: amount, Currency: storedCurrency, Reason: reason, State: "open", FirstSeenAt: now, LastSeenAt: now, Count: 1})
}

func validPaymentConflict(id string, c PaymentConflict) bool {
	return c.ID == id && paymentConflictIDPattern.MatchString(id) && c.ChannelID != "" && c.AmountCents >= 0 && c.Count >= 1 && paymentConflictReasons[c.Reason] && (c.State == "open" || c.State == "resolved") && c.FirstSeenAt > 0 && c.LastSeenAt >= c.FirstSeenAt
}

func openPaymentConflicts(s *State) int {
	n := 0
	for _, c := range ListDocs[PaymentConflict](s, "payment_conflicts") {
		if c.State == "open" {
			n++
		}
	}
	return n
}

func (a *App) paymentConflicts(w http.ResponseWriter, r *http.Request) {
	if _, status, err := a.adminWithStatus(r); err != nil {
		commerceError(w, status, err)
		return
	}
	filter := r.URL.Query().Get("state")
	if filter != "" && filter != "open" && filter != "resolved" && filter != "all" {
		commerceError(w, 400, errors.New("state 须为 open、resolved 或 all"))
		return
	}
	out := []PaymentConflict{}
	err := a.Store.View(func(s *State) error {
		for _, c := range ListDocs[PaymentConflict](s, "payment_conflicts") {
			if filter == "" || filter == "all" || c.State == filter {
				out = append(out, c)
			}
		}
		return nil
	})
	if err != nil {
		commerceError(w, 500, errors.New("付款冲突记录读取失败"))
		return
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].LastSeenAt != out[j].LastSeenAt {
			return out[i].LastSeenAt > out[j].LastSeenAt
		}
		return out[i].ID < out[j].ID
	})
	WriteJSON(w, 200, map[string]any{"conflicts": out})
}

func (a *App) resolvePaymentConflict(w http.ResponseWriter, r *http.Request) {
	admin, status, err := a.adminWithStatus(r)
	if err != nil {
		commerceError(w, status, err)
		return
	}
	var in struct {
		Note            string `json:"note"`
		RefundReference string `json:"refundReference"`
	}
	if err := Decode(r, &in); err != nil {
		commerceError(w, 400, err)
		return
	}
	note, err := resolveNote(in.Note)
	if err != nil {
		commerceError(w, 400, err)
		return
	}
	reference, err := refundReference(in.RefundReference)
	if err != nil {
		commerceError(w, 400, err)
		return
	}
	id := r.PathValue("id")
	var out PaymentConflict
	err = a.Store.Update(func(s *State) error {
		c, ok := LoadDoc[PaymentConflict](s, "payment_conflicts", id)
		if !ok || !paymentConflictIDPattern.MatchString(id) {
			return commerceStatusError{http.StatusNotFound, "付款冲突记录不存在"}
		}
		if c.State != "open" {
			return commerceStatusError{http.StatusConflict, "付款冲突记录已结案"}
		}
		c.State, c.ResolvedAt, c.ResolvedBy, c.ResolutionNote, c.RefundReference = "resolved", time.Now().UnixMilli(), admin.ID, note, reference
		if err := SaveDoc(s, "payment_conflicts", id, c); err != nil {
			return err
		}
		out = c
		return commerceAuditNote(s, admin.ID, "payment_conflict.resolve", id, note)
	})
	if err != nil {
		commerceError(w, commerceStatus(err, 500), err)
		return
	}
	WriteJSON(w, 200, out)
}

func commerceLog() *slog.Logger { return slog.Default().With("component", "payments") }

// limitLog bounds externally supplied identifiers before they reach a log.
func limitLog(v string, n int) string {
	v, _ = truncateBytes(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, v), n)
	return v
}

// paymentLogAttrs carries only bounded identifiers and a fixed reason code;
// never a key, a signature, the whole form or an administrator note.
func paymentLogAttrs(channelID, outTradeNo, tradeNo, reason string) []any {
	return []any{"channelId", limitLog(channelID, 64), "outTradeNo", limitLog(outTradeNo, 128), "tradeNo", limitLog(tradeNo, 128), "reason", reason}
}
