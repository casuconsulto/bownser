package statestore

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const validDoc = `{
  "v": 1,
  "type_order": ["rooms", "dms"],
  "rooms": {
    "pinned": [{"kind": "entry", "id": "irc:oz:ircd.chat:#tcpdirect"}],
    "order": ["g-projects", "$rooms"],
    "groups": {"g-projects": {"name": "projects", "color": "mint",
      "entries": ["irc:oz:ircd.chat:#casuconsulto"]}},
    "bucket": ["irc:ircd.chat:#alpha"]
  },
  "dms": {"pinned": [], "order": ["$dms"], "groups": {},
    "bucket": ["irc:oz:ircd.chat:sniff"]}
}`

func TestParseLayoutValidNormalizesLegacy(t *testing.T) {
	doc, err := ParseLayout(json.RawMessage(validDoc), "oz")
	if err != nil {
		t.Fatal(err)
	}
	if got := doc.Rooms.Bucket[0]; got != "irc:oz:ircd.chat:#alpha" {
		t.Errorf("legacy id not normalized: %q", got)
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var round Layout
	if err := json.Unmarshal(out, &round); err != nil {
		t.Fatal(err)
	}
	if err := round.validate("oz"); err != nil {
		t.Errorf("round-trip doc no longer validates: %v", err)
	}
}

func TestParseLayoutPreservesUnknownFields(t *testing.T) {
	raw := strings.Replace(validDoc, `"v": 1,`,
		`"v": 1, "future_field": {"x": [1, 2]},`, 1)
	raw = strings.Replace(raw, `"name": "projects",`,
		`"name": "projects", "icon": "star",`, 1)
	doc, err := ParseLayout(json.RawMessage(raw), "oz")
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(doc)
	if !strings.Contains(string(out), `"future_field":{"x":[1,2]}`) {
		t.Errorf("unknown doc field dropped: %s", out)
	}
	if !strings.Contains(string(out), `"icon":"star"`) {
		t.Errorf("unknown group field dropped: %s", out)
	}
}

func TestParseLayoutRejects(t *testing.T) {
	cases := []struct {
		name string
		doc  string
		want string
	}{
		{"version 2", strings.Replace(validDoc, `"v": 1`, `"v": 2`, 1),
			"unsupported layout version"},
		{"type order dup", strings.Replace(validDoc,
			`["rooms", "dms"]`, `["rooms", "rooms"]`, 1), "type_order"},
		{"missing tree field", strings.Replace(validDoc,
			`"bucket": ["irc:oz:ircd.chat:sniff"]`, `"buckett": []`, 1),
			"missing field \"bucket\""},
		{"duplicate home group+bucket", strings.Replace(validDoc,
			`"bucket": ["irc:ircd.chat:#alpha"]`,
			`"bucket": ["irc:oz:ircd.chat:#casuconsulto"]`, 1), "two homes"},
		{"duplicate home legacy alias", strings.Replace(validDoc,
			`"bucket": ["irc:ircd.chat:#alpha"]`,
			`"bucket": ["irc:ircd.chat:#tcpdirect"]`, 1), "two homes"},
		{"dm in rooms tree", strings.Replace(validDoc,
			`"bucket": ["irc:ircd.chat:#alpha"]`,
			`"bucket": ["irc:oz:ircd.chat:sniff"]`, 1), "cannot live in the rooms tree"},
		{"room in dms group", strings.Replace(validDoc,
			`"dms": {"pinned": [], "order": ["$dms"], "groups": {},`,
			`"dms": {"pinned": [], "order": ["g-x", "$dms"], "groups": {"g-x": {"name": "x", "entries": ["irc:oz:ircd.chat:#nope"]}},`, 1),
			"cannot live in the dms tree"},
		{"group pinned and in order", strings.Replace(validDoc,
			`"pinned": [{"kind": "entry", "id": "irc:oz:ircd.chat:#tcpdirect"}]`,
			`"pinned": [{"kind": "group", "id": "g-projects"}]`, 1),
			"both pinned and in order"},
		{"group nowhere", strings.Replace(validDoc,
			`"order": ["g-projects", "$rooms"]`, `"order": ["$rooms"]`, 1),
			"neither pinned nor order"},
		{"bucket missing", strings.Replace(validDoc,
			`"order": ["g-projects", "$rooms"]`, `"order": ["g-projects"]`, 1),
			"bucket \"$rooms\" missing"},
		{"foreign bucket", strings.Replace(validDoc,
			`"order": ["g-projects", "$rooms"]`, `"order": ["g-projects", "$dms"]`, 1),
			"other tree's bucket"},
		{"bucket pinned", strings.Replace(validDoc,
			`"pinned": [{"kind": "entry", "id": "irc:oz:ircd.chat:#tcpdirect"}]`,
			`"pinned": [{"kind": "group", "id": "$rooms"}]`, 1),
			"does not exist"},
		{"group id reused across trees", strings.Replace(validDoc,
			`"dms": {"pinned": [], "order": ["$dms"], "groups": {},`,
			`"dms": {"pinned": [], "order": ["g-projects", "$dms"], "groups": {"g-projects": {"name": "x", "entries": []}},`, 1),
			"used in both"},
		{"bad group id", strings.ReplaceAll(validDoc, "g-projects", "projects"),
			"g- plus an opaque token"},
		{"group name too long", strings.Replace(validDoc,
			`"name": "projects"`, `"name": "`+strings.Repeat("x", 65)+`"`, 1),
			"name must be 1-64"},
		{"bad color token", strings.Replace(validDoc,
			`"color": "mint"`, `"color": "mint green"`, 1), "not a token"},
		{"bad entry id", strings.Replace(validDoc,
			`"bucket": ["irc:ircd.chat:#alpha"]`, `"bucket": ["#alpha"]`, 1),
			"bad conversation id"},
		{"pinned kind bogus", strings.Replace(validDoc,
			`"kind": "entry"`, `"kind": "bucket"`, 1), "must be \"entry\" or \"group\""},
		{"order unknown item", strings.Replace(validDoc,
			`"order": ["g-projects", "$rooms"]`, `"order": ["g-nope", "$rooms"]`, 1),
			"not a group"},
		{"not an object", `[1,2]`, "layout doc"},
		{"null doc", `null`, "layout doc"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseLayout(json.RawMessage(tc.doc), "oz")
			if err == nil {
				t.Fatalf("accepted, want rejection containing %q", tc.want)
			}
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("error %T %v is not a ValidationError", err, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("reason %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

func TestParseLayoutCaps(t *testing.T) {
	// doc bytes cap
	big := `{"v":1,"pad":"` + strings.Repeat("x", MaxDocBytes) + `"}`
	if _, err := ParseLayout(json.RawMessage(big), "oz"); err == nil ||
		!strings.Contains(err.Error(), "cap is") {
		t.Errorf("oversize doc: %v", err)
	}
	// group cap
	var b strings.Builder
	b.WriteString(`{"v":1,"type_order":["rooms","dms"],"rooms":{"pinned":[],"order":[`)
	for i := 0; i <= MaxGroups; i++ {
		fmt.Fprintf(&b, `"g-%d",`, i)
	}
	b.WriteString(`"$rooms"],"groups":{`)
	for i := 0; i <= MaxGroups; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `"g-%d":{"name":"n","entries":[]}`, i)
	}
	b.WriteString(`},"bucket":[]},"dms":{"pinned":[],"order":["$dms"],"groups":{},"bucket":[]}}`)
	if _, err := ParseLayout(json.RawMessage(b.String()), "oz"); err == nil ||
		!strings.Contains(err.Error(), "groups, cap is") {
		t.Errorf("group cap: %v", err)
	}
	// entry cap
	b.Reset()
	b.WriteString(`{"v":1,"type_order":["rooms","dms"],"rooms":{"pinned":[],"order":["$rooms"],"groups":{},"bucket":[`)
	for i := 0; i <= MaxEntryIDs; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `"irc:oz:ircd.chat:#c%d"`, i)
	}
	b.WriteString(`]},"dms":{"pinned":[],"order":["$dms"],"groups":{},"bucket":[]}}`)
	if _, err := ParseLayout(json.RawMessage(b.String()), "oz"); err == nil ||
		!strings.Contains(err.Error(), "entry ids, cap is") {
		t.Errorf("entry cap: %v", err)
	}
}

// fixture contract: go/state/fixtures/layout/*.json pin the
// render algorithm both clients implement.
func TestRenderFixtures(t *testing.T) {
	dir := filepath.Join("..", "..", "state", "fixtures", "layout")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	ran := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		ran++
		t.Run(e.Name(), func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			var fx struct {
				Doc           json.RawMessage `json:"doc"`
				Conversations []Conversation  `json:"conversations"`
				Expect        RenderResult    `json:"expect"`
			}
			if err := json.Unmarshal(data, &fx); err != nil {
				t.Fatal(err)
			}
			var doc *Layout
			if string(fx.Doc) != "null" {
				// render tolerance fixtures may be docs the
				// validator rejects; decode without validating.
				doc = &Layout{}
				if err := json.Unmarshal(fx.Doc, doc); err != nil {
					t.Fatal(err)
				}
			}
			got := Render(doc, fx.Conversations, "oz")
			if !reflect.DeepEqual(got.Pinned, fx.Expect.Pinned) {
				t.Errorf("pinned\n got %v\nwant %v", got.Pinned, fx.Expect.Pinned)
			}
			if !reflect.DeepEqual(got.Regular, fx.Expect.Regular) {
				t.Errorf("regular\n got %v\nwant %v", got.Regular, fx.Expect.Regular)
			}
			if !reflect.DeepEqual(got.Nav, fx.Expect.Nav) {
				t.Errorf("nav\n got %v\nwant %v", got.Nav, fx.Expect.Nav)
			}
			// no-intermingling invariant on every fixture:
			// pinned and regular each partition by type.
			assertPartitioned(t, "pinned", got.Pinned)
			assertPartitioned(t, "regular", got.Regular)
		})
	}
	if ran == 0 {
		t.Fatal("no fixtures ran")
	}
}

func assertPartitioned(t *testing.T, label string, ids []string) {
	t.Helper()
	seen := map[string]bool{}
	prev := ""
	for _, id := range ids {
		typ := EntryType(id)
		if typ != prev {
			if seen[typ] {
				t.Errorf("%s interleaves types: %v", label, ids)
				return
			}
			seen[typ] = true
			prev = typ
		}
	}
}

func TestEntryType(t *testing.T) {
	for id, want := range map[string]string{
		"irc:oz:ircd.chat:#tcpdirect": "rooms",
		"irc:oz:ircd.chat:&local":     "rooms",
		"irc:oz:ircd.chat:sniff":      "dms",
		"irc:ircd.chat:#tcpdirect":    "rooms",
		"irc:ircd.chat:sniff":         "dms",
		"messenger:123":               "",
		"irc:oz:ircd.chat:":           "",
		"irc:oz:ircd.chat:#a b":       "",
	} {
		if got := EntryType(id); got != want {
			t.Errorf("EntryType(%q) = %q, want %q", id, got, want)
		}
	}
}
