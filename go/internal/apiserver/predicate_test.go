package apiserver

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestQueryBuilder(t *testing.T) {
	pred, err := NewQuery().TypeIn("privmsg", "notice").
		NickNotIn("oz", "tacitus").Word("oz").Since(100).Build()
	if err != nil {
		t.Fatal(err)
	}
	if len(pred.Types) != 2 || pred.TextWord != "oz" ||
		pred.SinceTS == nil || *pred.SinceTS != 100 {
		t.Fatalf("pred = %+v", pred)
	}
	if _, err := NewQuery().Build(); err == nil {
		t.Fatal("empty builder accepted")
	}
	if _, err := NewQuery().NickIn(make([]string, 33)...).Build(); err == nil {
		t.Fatal("over-cap nick_in accepted")
	}
	legacy, _ := NewQuery().Q("banana").Build()
	if !legacy.LegacyOnly() {
		t.Fatal("q-only predicate not legacy")
	}
}

func TestSearchPredicatePostAndValidation(t *testing.T) {
	arc := &fakeArchive{}
	base, tok := readServer(t, arc)
	testConv := url.QueryEscape("irc:irc.example:#tcpdirect")
	_ = testConv
	conv := "irc:irc.example:#tcpdirect"
	// predicate post reaches archive with fields intact
	r := postJSON(t, base+"/search", tok,
		`{"predicate":{"types":["privmsg"],"text_word":"oz",`+
			`"nick_not_in":["oz"]},"conversation":"`+conv+`","limit":10}`)
	if r.StatusCode != 200 {
		t.Fatalf("predicate search: %d", r.StatusCode)
	}
	if arc.lastPred.TextWord != "oz" || len(arc.lastPred.Types) != 1 {
		t.Fatalf("archive pred = %+v", arc.lastPred)
	}
	// unknown field rejects, archive untouched
	calls := arc.searchCalls
	r = postJSON(t, base+"/search", tok,
		`{"predicate":{"regex":".*"},"conversation":"`+conv+`"}`)
	if r.StatusCode != 400 || arc.searchCalls != calls {
		t.Fatalf("unknown field: %d calls %d->%d",
			r.StatusCode, calls, arc.searchCalls)
	}
	// empty predicate rejects
	r = postJSON(t, base+"/search", tok, `{"predicate":{}}`)
	if r.StatusCode != 400 {
		t.Fatalf("empty predicate: %d", r.StatusCode)
	}
	// injection-shaped values are data: accepted, passed through
	r = postJSON(t, base+"/search", tok,
		`{"predicate":{"text_contains":"' OR 1=1 --"},`+
			`"conversation":"`+conv+`"}`)
	if r.StatusCode != 200 ||
		!strings.Contains(arc.lastPred.TextContains, "OR 1=1") {
		t.Fatalf("injection value: %d %+v", r.StatusCode, arc.lastPred)
	}
}

func postJSON(t *testing.T, url, bearer, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest("POST", url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}
