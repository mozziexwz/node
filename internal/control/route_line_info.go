package control

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// RouteLineInfo tells users which carrier lines a route takes from China
// Telecom, China Unicom and China Mobile. It is display only: forwarding,
// billing and admission never read it, so it can change while users hold
// rules on the route.
type RouteLineInfo struct {
	// Mode is "same" (one line each way), "split" (separate outbound and
	// return lines) or "private" (a dedicated line with no public internet;
	// pages show fixed text for it, so it carries no lines).
	Mode     string       `json:"mode"`
	Lines    CarrierLines `json:"lines,omitzero"`
	Outbound CarrierLines `json:"outbound,omitzero"` // China to the node
	Return   CarrierLines `json:"return,omitzero"`   // the node back to China
}

// CarrierLines holds one line name per carrier; a blank one is not shown.
type CarrierLines struct {
	Telecom string `json:"telecom,omitempty"`
	Unicom  string `json:"unicom,omitempty"`
	Mobile  string `json:"mobile,omitempty"`
}

const routeLineTextMax = 40

func (c *CarrierLines) normalize() error {
	for _, field := range []*string{&c.Telecom, &c.Unicom, &c.Mobile} {
		*field = strings.TrimSpace(*field)
		if utf8.RuneCountInString(*field) > routeLineTextMax {
			return fmt.Errorf("线路说明每项最多 %d 个字", routeLineTextMax)
		}
		if strings.IndexFunc(*field, unicode.IsControl) >= 0 {
			return errors.New("线路说明不能包含换行或控制字符")
		}
	}
	return nil
}

// normalizeRouteLineInfo trims a submitted line description and drops the
// lines its mode does not use. No mode, or lines left all blank, leaves
// nothing to show and clears it.
func normalizeRouteLineInfo(info *RouteLineInfo) (*RouteLineInfo, error) {
	if info == nil {
		return nil, nil
	}
	out := *info
	out.Mode = strings.TrimSpace(out.Mode)
	for _, lines := range []*CarrierLines{&out.Lines, &out.Outbound, &out.Return} {
		if err := lines.normalize(); err != nil {
			return nil, err
		}
	}
	switch out.Mode {
	case "":
		return nil, nil
	case "same":
		out.Outbound, out.Return = CarrierLines{}, CarrierLines{}
		if out.Lines == (CarrierLines{}) {
			return nil, nil
		}
	case "split":
		out.Lines = CarrierLines{}
		if out.Outbound == (CarrierLines{}) && out.Return == (CarrierLines{}) {
			return nil, nil
		}
	case "private":
		out.Lines, out.Outbound, out.Return = CarrierLines{}, CarrierLines{}, CarrierLines{}
	default:
		return nil, errors.New("线路说明类型须为双程线路、去程/回程线路或专线")
	}
	return &out, nil
}
