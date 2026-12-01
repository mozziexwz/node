package control

import (
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// Manual settlement of verified payments that landed in paid_review. An
// offline gateway refund is two-phase: lock the order first (refund_pending),
// refund at the gateway, then record the refund reference. The lock stops a
// parallel wallet credit or fulfillment from paying the member twice.
const (
	resolveFulfill        = "fulfill"
	resolveCreditWallet   = "credit_wallet"
	resolveStartRefund    = "start_offline_refund"
	resolveCompleteRefund = "complete_offline_refund"
	resolveReopenReview   = "reopen_review"
)

// orderResolveCheck is the live fulfillment judgement shown in the admin
// resolution dialog. It is recomputed on every read and on submit.
type orderResolveCheck struct {
	Fulfillable      bool   `json:"fulfillable"`
	Reason           string `json:"reason,omitempty"`
	SeatShortage     bool   `json:"seatShortage"`
	ActiveHolders    int64  `json:"activeHolders"`
	ReservedSeats    int64  `json:"reservedSeats"`
	MaxActiveHolders int64  `json:"maxActiveHolders"`
	CurrentPlanID    string `json:"currentPlanId,omitempty"`
	CurrentPlanName  string `json:"currentPlanName,omitempty"`
}

func resolveNote(note string) (string, error) {
	note = strings.TrimSpace(note)
	if n := utf8.RuneCountInString(note); n < 2 || n > 200 {
		return "", errors.New("处置备注须为 2–200 个字符")
	}
	return note, nil
}

func refundReference(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if n := utf8.RuneCountInString(ref); n < 4 || n > 128 {
		return "", errors.New("退款凭证须为 4–128 个字符")
	}
	return ref, nil
}

// resolveFulfillCheck evaluates every condition of a manual fulfillment
// without changing anything. A seat shortage is reported separately because
// only it may be overridden.
func resolveFulfillCheck(s *State, o Order, usage *planSeatUsage, now int64) (reason string, seatShortage bool) {
	u := s.Users[o.UserID]
	switch {
	case boolSetting(s, "maintenance"):
		return "站点维护期间暂停补发权益，可转入枫叶或走线下退款", false
	case u == nil || u.Status != "active":
		return "原用户不存在或已停用，只能走线下退款", false
	case entitlementVersion(s, u.ID) != o.EntitlementVersion:
		return "兑换创建后用户权益已变更，只能转入枫叶或走线下退款", false
	case boolSetting(s, "purchaseRequireVerifiedEmail") && u.EmailVerifiedAt == 0:
		return "当前兑换要求验证邮箱", false
	case !purchaseAllowed(u, now):
		return "用户不满足再次兑换门槛", false
	}
	if err := planPolicyAllowed(s, o.Plan, u, now); err != nil {
		return err.Error(), false
	}
	if err := planPurchaseLimit(s, o.Plan, u.ID); err != nil {
		return err.Error(), false
	}
	if !usage.allowed(o.Plan.ID, u.ID, o.ID, seatNew) {
		return "", true
	}
	return "", false
}

func orderResolveView(s *State, o Order, usage *planSeatUsage) *orderResolveCheck {
	if o.State != "paid_review" {
		return nil
	}
	reason, short := resolveFulfillCheck(s, o, usage, usage.now)
	check := &orderResolveCheck{Fulfillable: reason == "", Reason: reason, SeatShortage: short, ActiveHolders: usage.activeHolders(o.Plan.ID), ReservedSeats: usage.reservedSeats(o.Plan.ID), MaxActiveHolders: usage.limit(o.Plan.ID)}
	if short && reason == "" {
		check.Reason = usage.summary(o.Plan.ID, planDisplayName(s, o.Plan.ID))
	}
	if planID := effectiveCurrentPlanID(s, s.Users[o.UserID], usage.now); planID != "" {
		check.CurrentPlanID, check.CurrentPlanName = planID, planDisplayName(s, planID)
	}
	return check
}

func (a *App) commerceResolveOrder(w http.ResponseWriter, r *http.Request) {
	admin, status, err := a.adminWithStatus(r)
	if err != nil {
		commerceError(w, status, err)
		return
	}
	var in struct {
		Action           string  `json:"action"`
		Note             string  `json:"note"`
		RefundReference  *string `json:"refundReference"`
		ForceExceedSeats *bool   `json:"forceExceedSeats"`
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
	switch in.Action {
	case resolveFulfill, resolveCreditWallet, resolveStartRefund, resolveCompleteRefund, resolveReopenReview:
	default:
		commerceError(w, 400, errors.New("未知处置动作"))
		return
	}
	reference := ""
	if in.Action == resolveCompleteRefund {
		if in.RefundReference == nil {
			commerceError(w, 400, errors.New("登记退款结案必须填写退款凭证"))
			return
		}
		if reference, err = refundReference(*in.RefundReference); err != nil {
			commerceError(w, 400, err)
			return
		}
	} else if in.RefundReference != nil {
		commerceError(w, 400, errors.New("只有登记退款结案可以填写退款凭证"))
		return
	}
	if in.ForceExceedSeats != nil && in.Action != resolveFulfill {
		commerceError(w, 400, errors.New("只有补发权益可以选择超额"))
		return
	}
	force := in.ForceExceedSeats != nil && *in.ForceExceedSeats
	var out orderView
	err = a.Store.Update(func(s *State) error {
		now := time.Now().UnixMilli()
		o, ok := LoadDoc[Order](s, "orders", r.PathValue("id"))
		if !ok {
			return errOrderNotFound
		}
		want := "paid_review"
		if in.Action == resolveCompleteRefund || in.Action == resolveReopenReview {
			want = "refund_pending"
		}
		if o.State != want {
			return commerceStatusError{http.StatusConflict, "兑换记录当前状态为 " + o.State + "，不能执行此处置"}
		}
		usage := buildPlanSeatUsage(s, now)
		action := "order.resolve." + in.Action
		switch in.Action {
		case resolveFulfill:
			reason, short := resolveFulfillCheck(s, o, usage, now)
			if reason != "" {
				return commerceStatusError{http.StatusConflict, reason}
			}
			mode := seatNew
			if short {
				if !force {
					return commerceStatusError{http.StatusConflict, usage.summary(o.Plan.ID, planDisplayName(s, o.Plan.ID))}
				}
				mode = seatForce
			}
			o.Resolution, o.ResolvedAt, o.ResolvedBy, o.ResolutionNote = "fulfilled", now, admin.ID, note
			// The entitlement period starts now; the original PaidAt stays.
			if err := fulfillOrderWithOptions(s, &o, s.Users[o.UserID], now, fulfillOptions{seat: mode, usage: usage}); err != nil {
				if isFulfillRejection(err) {
					return commerceStatusError{http.StatusConflict, err.Error()}
				}
				return err
			}
			// The account now holds this entitlement; an online order it
			// still had open would stack on it and keep a second seat.
			if err := cancelAccountPendingOrders(s, o.UserID, now); err != nil {
				return err
			}
			if short {
				if err := commerceAuditNote(s, admin.ID, "order.resolve.fulfill.force_exceed_seats", o.ID, note); err != nil {
					return err
				}
			}
		case resolveCreditWallet:
			u := s.Users[o.UserID]
			if u == nil || u.Status != "active" {
				return commerceStatusError{http.StatusConflict, "原用户不存在或已停用，请走线下退款两阶段流程"}
			}
			if err := appendLedger(s, u, o.AmountCents, "refund_wallet", o.ID, "异常付款转入枫叶", now); err != nil {
				return commerceStatusError{http.StatusConflict, "转入枫叶失败：" + err.Error()}
			}
			o.State, o.Resolution, o.ResolvedAt, o.ResolvedBy, o.ResolutionNote = "refunded", "credited_wallet", now, admin.ID, note
		case resolveStartRefund:
			o.State, o.RefundLockedAt, o.RefundLockedBy, o.ResolutionNote = "refund_pending", now, admin.ID, note
		case resolveCompleteRefund:
			o.State, o.Resolution, o.ResolvedAt, o.ResolvedBy, o.ResolutionNote, o.RefundReference = "refunded", "refunded_offline", now, admin.ID, note, reference
		case resolveReopenReview:
			o.State, o.RefundLockedAt, o.RefundLockedBy, o.ResolutionNote = "paid_review", 0, "", note
		}
		o.PaymentURL = ""
		if err := SaveDoc(s, "orders", o.ID, o); err != nil {
			return err
		}
		if err := commerceAuditNote(s, admin.ID, action, o.ID, note); err != nil {
			return err
		}
		out = adminOrderView(s, o, buildPlanSeatUsage(s, now))
		return nil
	})
	if err != nil {
		commerceError(w, commerceStatus(err, 500), err)
		return
	}
	commerceLog().Info("order resolved", "orderId", limitLog(out.ID, 64), "action", in.Action, "state", out.State)
	WriteJSON(w, 200, out)
}

// adminWithStatus separates "not signed in" (401) from "not an admin" (403).
func (a *App) adminWithStatus(r *http.Request) (*User, int, error) {
	u, err := a.User(r)
	if err != nil {
		return nil, http.StatusUnauthorized, err
	}
	if u.Role != "admin" {
		return nil, http.StatusForbidden, errors.New("仅管理员可执行此操作")
	}
	return u, 0, nil
}
