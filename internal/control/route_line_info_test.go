package control

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestNormalizeRouteLineInfo(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   *RouteLineInfo
		want *RouteLineInfo
	}{
		{"omitted", nil, nil},
		{"no mode clears", &RouteLineInfo{Lines: CarrierLines{Telecom: "CN2"}}, nil},
		{"same trims and drops split lines",
			&RouteLineInfo{Mode: " same ", Lines: CarrierLines{Telecom: " CN2 GIA ", Unicom: " "}, Outbound: CarrierLines{Mobile: "CMI"}},
			&RouteLineInfo{Mode: "same", Lines: CarrierLines{Telecom: "CN2 GIA"}}},
		{"same left blank clears", &RouteLineInfo{Mode: "same", Lines: CarrierLines{Mobile: "  "}}, nil},
		{"split keeps one side",
			&RouteLineInfo{Mode: "split", Lines: CarrierLines{Telecom: "x"}, Return: CarrierLines{Unicom: "9929"}},
			&RouteLineInfo{Mode: "split", Return: CarrierLines{Unicom: "9929"}}},
		{"split left blank clears", &RouteLineInfo{Mode: "split"}, nil},
		{"private carries no lines",
			&RouteLineInfo{Mode: "private", Lines: CarrierLines{Telecom: "公网"}, Outbound: CarrierLines{Unicom: "x"}},
			&RouteLineInfo{Mode: "private"}},
	} {
		got, err := normalizeRouteLineInfo(tc.in)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %+v %v, want %+v", tc.name, got, err, tc.want)
		}
	}
	for _, bad := range []*RouteLineInfo{
		{Mode: "fast"},
		{Mode: "same", Lines: CarrierLines{Unicom: strings.Repeat("长", routeLineTextMax+1)}},
		{Mode: "split", Return: CarrierLines{Mobile: "CMI\nCMIN2"}},
	} {
		if _, err := normalizeRouteLineInfo(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if got, err := normalizeRouteLineInfo(&RouteLineInfo{Mode: "same", Lines: CarrierLines{Unicom: strings.Repeat("长", routeLineTextMax)}}); err != nil || got == nil {
		t.Errorf("40 characters refused: %v", err)
	}
}

// The line description is display only, so it saves while a user holds a
// rule on the route, users see it, and an editor that omits it keeps it.
func TestRouteLineInfoSavedShownAndKept(t *testing.T) {
	f := newRelayV2Fixture(t)
	admin := &User{ID: "admin", Role: "admin", Status: "active"}
	var route Route
	if err := f.app.Store.View(func(s *State) error {
		route, _ = LoadDoc[Route](s, "routes", "route")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	route.Name = "日本 CN2"
	put := func(in Route) *httptest.ResponseRecorder {
		return commerceTestRequest(f.mux, admin, http.MethodPut, "/api/admin/routes/route", in)
	}
	stored := func() *RouteLineInfo {
		var out *RouteLineInfo
		if err := f.app.Store.View(func(s *State) error {
			saved, _ := LoadDoc[Route](s, "routes", "route")
			out = saved.LineInfo
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	want := &RouteLineInfo{Mode: "split", Outbound: CarrierLines{Telecom: "163", Mobile: "CMI"}, Return: CarrierLines{Telecom: "CN2 GIA"}}

	edit := route
	edit.LineInfo = &RouteLineInfo{Mode: "split", Outbound: CarrierLines{Telecom: " 163 ", Mobile: "CMI"}, Return: CarrierLines{Telecom: "CN2 GIA"}}
	if w := put(edit); w.Code != http.StatusOK {
		t.Fatalf("save with a user rule on the route: %d %s", w.Code, w.Body.String())
	}
	if got := stored(); !reflect.DeepEqual(got, want) {
		t.Fatalf("stored %+v, want %+v", got, want)
	}

	w := commerceTestRequest(f.mux, f.user, http.MethodGet, "/api/routes", nil)
	var listed struct {
		Routes []Route `json:"routes"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil || len(listed.Routes) != 1 {
		t.Fatalf("user route list: %v %s", err, w.Body.String())
	}
	if !reflect.DeepEqual(listed.Routes[0].LineInfo, want) {
		t.Fatalf("user sees %+v, want %+v", listed.Routes[0].LineInfo, want)
	}

	edit.LineInfo = nil // an older editor sends no lineInfo at all
	if w := put(edit); w.Code != http.StatusOK {
		t.Fatal(w.Body.String())
	}
	if got := stored(); !reflect.DeepEqual(got, want) {
		t.Fatalf("omitted lineInfo changed it to %+v", got)
	}

	for _, bad := range []*RouteLineInfo{{Mode: "fast"}, {Mode: "same", Lines: CarrierLines{Telecom: strings.Repeat("x", routeLineTextMax+1)}}} {
		edit.LineInfo = bad
		if w := put(edit); w.Code != http.StatusBadRequest {
			t.Fatalf("bad lineInfo %+v: %d %s", bad, w.Code, w.Body.String())
		}
	}
	if got := stored(); !reflect.DeepEqual(got, want) {
		t.Fatalf("refused save changed it to %+v", got)
	}

	edit.LineInfo = &RouteLineInfo{} // "不显示"
	if w := put(edit); w.Code != http.StatusOK {
		t.Fatal(w.Body.String())
	}
	if got := stored(); got != nil {
		t.Fatalf("empty mode kept %+v", got)
	}
	w = commerceTestRequest(f.mux, f.user, http.MethodGet, "/api/routes", nil)
	if strings.Contains(w.Body.String(), "lineInfo") {
		t.Fatalf("cleared lineInfo still listed: %s", w.Body.String())
	}
}
