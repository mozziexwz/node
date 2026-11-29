package control

import (
	"errors"
	"fmt"
	"sort"
)

// planSeatMax bounds Plan.MaxActiveHolders; 0 means unlimited.
const planSeatMax = int64(1000000)

var errPlanSeatsFull = errors.New("该权益当前名额已满")

// seatMode is chosen explicitly by each fulfillment caller. It cannot be
// inferred from the order state: a balance order is also an unsaved pending
// order right before it is fulfilled.
type seatMode int

const (
	// seatNew requires a free seat unless the user already holds this plan.
	seatNew seatMode = iota
	// seatReserved requires this exact order to own a granted reservation.
	seatReserved
	// seatForce skips only the seat check (audited manual over-allocation).
	seatForce
)

// planSeatUsage is computed once per transaction from the unchanged state.
// Every decision in that transaction must reuse it: recomputing after the
// order under evaluation changed would break the waitlist order.
type planSeatUsage struct {
	now        int64
	limits     map[string]int64
	holders    map[string]map[string]bool
	holderPlan map[string]string
	candidates map[string]int64
	granted    map[string]map[string]string
	waitlisted map[string]bool
}

func validPlanSeatLimit(v int64) bool { return v >= 0 && v <= planSeatMax }

// seatCandidateOrder reports whether a pending order can hold a reservation.
// Expired or orphaned orders never reserve, even before the expiry job runs.
func seatCandidateOrder(s *State, o Order, now int64) bool {
	if o.State != "pending" || o.ExpiresAt <= now || o.AmountCents <= 0 || o.ChannelID == "" || o.ChannelID == "balance" || o.Plan.ID == "" {
		return false
	}
	u := s.Users[o.UserID]
	return u != nil && u.Status == "active"
}

func seatOrderBefore(a, b Order) bool {
	if a.CreatedAt != b.CreatedAt {
		return a.CreatedAt < b.CreatedAt
	}
	return a.ID < b.ID
}

func buildPlanSeatUsage(s *State, now int64) *planSeatUsage {
	usage := &planSeatUsage{now: now, limits: map[string]int64{}, holders: map[string]map[string]bool{}, holderPlan: map[string]string{}, candidates: map[string]int64{}, granted: map[string]map[string]string{}, waitlisted: map[string]bool{}}
	for _, p := range ListDocs[Plan](s, "plans") {
		usage.limits[p.ID] = p.MaxActiveHolders
	}
	orders := ListDocs[Order](s, "orders")
	latest := map[string]Order{}
	pending := []Order{}
	for _, o := range orders {
		if o.State == "paid" && o.Plan.ID != "" {
			prev, found := latest[o.UserID]
			if !found || o.PaidAt > prev.PaidAt || o.PaidAt == prev.PaidAt && o.CreatedAt > prev.CreatedAt || o.PaidAt == prev.PaidAt && o.CreatedAt == prev.CreatedAt && o.ID > prev.ID {
				latest[o.UserID] = o
			}
		}
		if seatCandidateOrder(s, o, now) {
			pending = append(pending, o)
		}
		// A historical order only supplies the limit when its plan is gone.
		if _, ok := usage.limits[o.Plan.ID]; !ok && o.Plan.ID != "" {
			usage.limits[o.Plan.ID] = o.Plan.MaxActiveHolders
		}
	}
	for id, u := range s.Users {
		if u == nil || u.Status != "active" || u.ExpiresAt <= now {
			continue
		}
		planID := u.PlanID
		if planID == "" {
			planID = latest[id].Plan.ID
		}
		if planID == "" {
			continue
		}
		if usage.holders[planID] == nil {
			usage.holders[planID] = map[string]bool{}
		}
		usage.holders[planID][id] = true
		usage.holderPlan[id] = planID
	}
	// One candidate per plan and user: the earliest order. Renewals by a
	// valid holder of the same plan never take another seat.
	earliest := map[string]map[string]Order{}
	for _, o := range pending {
		if usage.holders[o.Plan.ID][o.UserID] {
			continue
		}
		if earliest[o.Plan.ID] == nil {
			earliest[o.Plan.ID] = map[string]Order{}
		}
		if prev, ok := earliest[o.Plan.ID][o.UserID]; !ok || seatOrderBefore(o, prev) {
			earliest[o.Plan.ID][o.UserID] = o
		}
	}
	for _, o := range pending {
		if usage.holders[o.Plan.ID][o.UserID] {
			continue
		}
		if first := earliest[o.Plan.ID][o.UserID]; first.ID != o.ID && usage.limits[o.Plan.ID] > 0 {
			usage.waitlisted[o.ID] = true
		}
	}
	for planID, byUser := range earliest {
		candidates := make([]Order, 0, len(byUser))
		for _, o := range byUser {
			candidates = append(candidates, o)
		}
		usage.candidates[planID] = int64(len(candidates))
		usage.granted[planID] = map[string]string{}
		limit := usage.limits[planID]
		k := int64(len(candidates))
		if limit > 0 {
			k = limit - int64(len(usage.holders[planID]))
			if k < 0 {
				k = 0
			}
			if int64(len(candidates)) > k {
				sort.Slice(candidates, func(i, j int) bool { return seatOrderBefore(candidates[i], candidates[j]) })
			}
		}
		for i, o := range candidates {
			if int64(i) < k {
				usage.granted[planID][o.UserID] = o.ID
			} else {
				usage.waitlisted[o.ID] = true
			}
		}
	}
	return usage
}

func (u *planSeatUsage) limit(planID string) int64 { return u.limits[planID] }

func (u *planSeatUsage) activeHolders(planID string) int64 { return int64(len(u.holders[planID])) }

func (u *planSeatUsage) reservedSeats(planID string) int64 { return int64(len(u.granted[planID])) }

// remainingSeats is meaningful only for a finite plan.
func (u *planSeatUsage) remainingSeats(planID string) int64 {
	limit := u.limits[planID]
	if limit <= 0 {
		return 0
	}
	k := limit - u.activeHolders(planID)
	if k < 0 {
		k = 0
	}
	remaining := k - u.reservedSeats(planID)
	if remaining < 0 {
		return 0
	}
	return remaining
}

func (u *planSeatUsage) isHolder(planID, userID string) bool { return u.holders[planID][userID] }

func (u *planSeatUsage) hasReservation(planID, userID, orderID string) bool {
	granted, ok := u.granted[planID][userID]
	return ok && (orderID == "" || granted == orderID)
}

func (u *planSeatUsage) seatWaitlisted(orderID string) bool { return u.waitlisted[orderID] }

// allowed is the single seat rule shared by ordering, callbacks and manual
// fulfillment. A valid holder of the same plan is always exempt.
func (u *planSeatUsage) allowed(planID, userID, orderID string, mode seatMode) bool {
	if mode == seatForce || u.limits[planID] <= 0 || u.isHolder(planID, userID) {
		return true
	}
	if mode == seatReserved {
		return orderID != "" && u.hasReservation(planID, userID, orderID)
	}
	return u.remainingSeats(planID) > 0
}

func (u *planSeatUsage) summary(planID, planName string) string {
	return fmt.Sprintf("权益「%s」名额已满（在持 %d / 预占 %d / 上限 %d）", planName, u.activeHolders(planID), u.reservedSeats(planID), u.limit(planID))
}

// seatConflictError maps a seat shortage in an account edit to 409, keeping
// every other validation error a 400.
type seatConflictError struct{ message string }

func (e seatConflictError) Error() string { return e.message }

// cancelAccountPendingOrders cancels every still-valid online pending order of
// an account that is being suspended, deleted or restored from suspension,
// so stale reservations never squeeze other members. Orders and their
// idempotency records stay; a late real payment goes to manual review.
func cancelAccountPendingOrders(s *State, userID string, now int64) error {
	for _, o := range ListDocs[Order](s, "orders") {
		if o.UserID != userID || o.State != "pending" || o.ExpiresAt <= now || o.AmountCents <= 0 || o.ChannelID == "balance" {
			continue
		}
		o.State = "cancelled"
		o.CancelledAt = now
		o.PaymentURL = ""
		if err := SaveDoc(s, "orders", o.ID, o); err != nil {
			return err
		}
	}
	return nil
}

// planDisplayName names a plan for messages, using the latest order snapshot
// when the plan itself was removed.
func planDisplayName(s *State, planID string) string {
	if p, ok := LoadDoc[Plan](s, "plans", planID); ok {
		return p.Name
	}
	for _, o := range ListDocs[Order](s, "orders") {
		if o.Plan.ID == planID && o.Plan.Name != "" {
			return o.Plan.Name
		}
	}
	return planID
}

// currentPlanOr resolves the current plan configuration, falling back to an
// order snapshot only when the plan itself no longer exists.
func currentPlanOr(s *State, snapshot Plan) Plan {
	if current, ok := LoadDoc[Plan](s, "plans", snapshot.ID); ok {
		return current
	}
	return snapshot
}
