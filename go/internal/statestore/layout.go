// package statestore is the daemon state store (go/STATE-STORE.md):
// named, typed, versioned per-user documents with server-side
// schema validation, rev-checked writes, and file persistence
// (state/<user>/<name>.json, atomic rename + fsync). layout is
// the first document; notify/toggles follow the same pattern.
//
// the render algorithm also lives here as the reference
// implementation both clients fixture-test against
// (go/state/fixtures/layout/*.json); the daemon itself never
// renders.
package statestore

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// caps (STATE-STORE.md): unknown ids are kept, bounded by these.
const (
	MaxDocBytes   = 64 << 10 // 64 KiB
	MaxGroups     = 100
	MaxEntryIDs   = 1000
	MaxGroupName  = 64 // chars
	MaxColorToken = 64
)

// ValidationError is a schema/model violation (api 422). Reason
// is client-facing: it names the broken rule so client bugs
// surface instead of silently normalizing.
type ValidationError struct{ Reason string }

func (e *ValidationError) Error() string { return e.Reason }

func invalid(format string, args ...any) error {
	return &ValidationError{Reason: fmt.Sprintf(format, args...)}
}

// Layout is the v1 layout document: two parallel trees, rooms
// and dms. nothing crosses between them. unknown fields at
// every level are preserved through a write (forward compat
// within a known version) via the Extra maps.
type Layout struct {
	V         int                        `json:"v"`
	TypeOrder []string                   `json:"type_order"`
	Rooms     Tree                       `json:"rooms"`
	DMs       Tree                       `json:"dms"`
	Extra     map[string]json.RawMessage `json:"-"`
}

// Tree is one object type's arrangement.
type Tree struct {
	Pinned []PinnedEntry              `json:"pinned"`
	Order  []string                   `json:"order"`
	Groups map[string]*Group          `json:"groups"`
	Bucket []string                   `json:"bucket"`
	Extra  map[string]json.RawMessage `json:"-"`
}

// PinnedEntry is one slot in a tree's pinned section: an entry
// or a whole group, interleaved in pinned order.
type PinnedEntry struct {
	Kind  string                     `json:"kind"` // entry | group
	ID    string                     `json:"id"`
	Extra map[string]json.RawMessage `json:"-"`
}

// Group is a flat, named, optionally colored set of entries of
// its tree's type. color is a free token; clients map tokens to
// palettes, unknown token = default.
type Group struct {
	Name    string                     `json:"name"`
	Color   string                     `json:"color,omitempty"`
	Entries []string                   `json:"entries"`
	Extra   map[string]json.RawMessage `json:"-"`
}

// tree returns the named tree ("rooms" | "dms").
func (l *Layout) tree(name string) *Tree {
	if name == "rooms" {
		return &l.Rooms
	}
	return &l.DMs
}

// bucketToken is a tree's derived-bucket id in its order list.
func bucketToken(tree string) string {
	if tree == "rooms" {
		return "$rooms"
	}
	return "$dms"
}

var (
	userSegmentRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	groupIDRe     = regexp.MustCompile(`^g-[A-Za-z0-9][A-Za-z0-9_-]*$`)
	colorTokenRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
)

// EntryType classifies a conversation id: "rooms" or "dms".
// the daemon's dm flag is itself derived from the target
// segment (#/&-prefixed = room, otherwise dm —
// daemon/apistate.go), so this is the same rule for known and
// unknown ids alike. "" = not a parseable irc conversation id.
func EntryType(id string) string {
	_, _, target, ok := splitEntryID(id)
	if !ok {
		return ""
	}
	if strings.HasPrefix(target, "#") || strings.HasPrefix(target, "&") {
		return "rooms"
	}
	return "dms"
}

// splitEntryID parses irc:<user>:<server>:<target> and the
// legacy irc:<server>:<target> (user = ""). segments must be
// non-empty and free of whitespace/control; the user segment
// must look like an account name (a dotted segment is a server
// hostname, i.e. a legacy id whose target contains a colon —
// not a shape the daemon mints, refused here).
func splitEntryID(id string) (user, server, target string, ok bool) {
	parts := strings.SplitN(id, ":", 4)
	if len(parts) < 3 || parts[0] != "irc" {
		return "", "", "", false
	}
	if len(parts) == 3 {
		server, target = parts[1], parts[2]
	} else {
		user, server, target = parts[1], parts[2], parts[3]
		if !userSegmentRe.MatchString(user) {
			return "", "", "", false
		}
	}
	if !validSegment(server) || !validSegment(target) {
		return "", "", "", false
	}
	return user, server, target, true
}

func validSegment(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r <= ' ' || r == 0x7f {
			return false
		}
	}
	return true
}

// NormalizeEntryID rewrites a legacy id to the full form for
// defaultUser; full ids pass through. "" = unparseable.
func NormalizeEntryID(id, defaultUser string) string {
	user, server, target, ok := splitEntryID(id)
	if !ok {
		return ""
	}
	if user == "" {
		user = defaultUser
	}
	return "irc:" + user + ":" + server + ":" + target
}

// --- unknown-field-preserving (un)marshal ----------------------
//
// each document type unmarshals known fields typed and keeps
// the rest raw; marshaling merges them back. a known field
// with the wrong json type is a validation error, not a
// silently dropped extra.

func splitFields(data []byte, known ...string) (map[string]json.RawMessage, map[string]json.RawMessage, error) {
	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, nil, err
	}
	if all == nil {
		return nil, nil, fmt.Errorf("not an object")
	}
	fields := map[string]json.RawMessage{}
	extra := map[string]json.RawMessage{}
	knownSet := map[string]bool{}
	for _, k := range known {
		knownSet[k] = true
	}
	for k, v := range all {
		if knownSet[k] {
			fields[k] = v
		} else {
			extra[k] = v
		}
	}
	return fields, extra, nil
}

func mergeFields(known any, extra map[string]json.RawMessage) ([]byte, error) {
	data, err := json.Marshal(known)
	if err != nil {
		return nil, err
	}
	if len(extra) == 0 {
		return data, nil
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, err
	}
	for k, v := range extra {
		all[k] = v
	}
	return json.Marshal(all)
}

func fieldInto(fields map[string]json.RawMessage, name string, dst any) error {
	raw, ok := fields[name]
	if !ok {
		return invalid("missing field %q", name)
	}
	if string(raw) == "null" {
		return invalid("field %q must not be null", name)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return invalid("field %q: %v", name, err)
	}
	return nil
}

func (l *Layout) UnmarshalJSON(data []byte) error {
	fields, extra, err := splitFields(data, "v", "type_order", "rooms", "dms")
	if err != nil {
		return invalid("layout doc: %v", err)
	}
	l.Extra = extra
	if err := fieldInto(fields, "v", &l.V); err != nil {
		return err
	}
	if err := fieldInto(fields, "type_order", &l.TypeOrder); err != nil {
		return err
	}
	if err := fieldInto(fields, "rooms", &l.Rooms); err != nil {
		return err
	}
	return fieldInto(fields, "dms", &l.DMs)
}

func (l Layout) MarshalJSON() ([]byte, error) {
	type layoutWire Layout
	wire := layoutWire(l)
	wire.Extra = nil
	return mergeFields(wire, l.Extra)
}

func (t *Tree) UnmarshalJSON(data []byte) error {
	fields, extra, err := splitFields(data, "pinned", "order", "groups", "bucket")
	if err != nil {
		return invalid("tree: %v", err)
	}
	t.Extra = extra
	if err := fieldInto(fields, "pinned", &t.Pinned); err != nil {
		return err
	}
	if err := fieldInto(fields, "order", &t.Order); err != nil {
		return err
	}
	if err := fieldInto(fields, "groups", &t.Groups); err != nil {
		return err
	}
	return fieldInto(fields, "bucket", &t.Bucket)
}

func (t Tree) MarshalJSON() ([]byte, error) {
	type treeWire Tree
	wire := treeWire(t)
	wire.Extra = nil
	return mergeFields(wire, t.Extra)
}

func (p *PinnedEntry) UnmarshalJSON(data []byte) error {
	fields, extra, err := splitFields(data, "kind", "id")
	if err != nil {
		return invalid("pinned entry: %v", err)
	}
	p.Extra = extra
	if err := fieldInto(fields, "kind", &p.Kind); err != nil {
		return err
	}
	return fieldInto(fields, "id", &p.ID)
}

func (p PinnedEntry) MarshalJSON() ([]byte, error) {
	type pinnedWire PinnedEntry
	wire := pinnedWire(p)
	wire.Extra = nil
	return mergeFields(wire, p.Extra)
}

func (g *Group) UnmarshalJSON(data []byte) error {
	fields, extra, err := splitFields(data, "name", "color", "entries")
	if err != nil {
		return invalid("group: %v", err)
	}
	g.Extra = extra
	if err := fieldInto(fields, "name", &g.Name); err != nil {
		return err
	}
	if raw, ok := fields["color"]; ok {
		if err := json.Unmarshal(raw, &g.Color); err != nil {
			return invalid("field \"color\": %v", err)
		}
	}
	return fieldInto(fields, "entries", &g.Entries)
}

func (g Group) MarshalJSON() ([]byte, error) {
	type groupWire Group
	wire := groupWire(g)
	wire.Extra = nil
	return mergeFields(wire, g.Extra)
}

// ParseLayout decodes + validates a layout document and
// returns it normalized (legacy entry ids rewritten to the
// full defaultUser form). defaultUser is the account legacy
// ids resolve to (the daemon's default account).
func ParseLayout(raw json.RawMessage, defaultUser string) (*Layout, error) {
	if len(raw) > MaxDocBytes {
		return nil, invalid("layout doc is %d bytes, cap is %d", len(raw), MaxDocBytes)
	}
	var doc Layout
	if err := json.Unmarshal(raw, &doc); err != nil {
		if ve, ok := err.(*ValidationError); ok {
			return nil, ve
		}
		return nil, invalid("layout doc: %v", err)
	}
	if err := doc.validate(defaultUser); err != nil {
		return nil, err
	}
	return &doc, nil
}

// validate enforces the model rules and normalizes entry ids
// in place. strict on write: every group sits in exactly one
// of pinned/order, the bucket sits in order exactly once, an
// entry has exactly one home in its own tree. (render is the
// tolerant side; see Render.)
func (l *Layout) validate(defaultUser string) error {
	if l.V != 1 {
		return invalid("unsupported layout version %d (this daemon writes v1)", l.V)
	}
	if len(l.TypeOrder) != 2 ||
		!((l.TypeOrder[0] == "rooms" && l.TypeOrder[1] == "dms") ||
			(l.TypeOrder[0] == "dms" && l.TypeOrder[1] == "rooms")) {
		return invalid("type_order must be [\"rooms\",\"dms\"] or [\"dms\",\"rooms\"]")
	}
	homes := map[string]string{} // entry id -> where it lives
	groupIDs := map[string]string{}
	totalGroups, totalEntries := 0, 0

	place := func(treeName, where, id string) (string, error) {
		normalized := NormalizeEntryID(id, defaultUser)
		if normalized == "" {
			return "", invalid("%s: bad conversation id %q", where, id)
		}
		if got := EntryType(normalized); got != treeName {
			return "", invalid("%s: %q is a %s entry, cannot live in the %s tree",
				where, normalized, got, treeName)
		}
		if prev, dup := homes[normalized]; dup {
			return "", invalid("entry %q has two homes: %s and %s",
				normalized, prev, where)
		}
		homes[normalized] = where
		totalEntries++
		return normalized, nil
	}

	for _, treeName := range []string{"rooms", "dms"} {
		tree := l.tree(treeName)
		if tree.Pinned == nil {
			tree.Pinned = []PinnedEntry{}
		}
		if tree.Order == nil {
			tree.Order = []string{}
		}
		if tree.Groups == nil {
			tree.Groups = map[string]*Group{}
		}
		if tree.Bucket == nil {
			tree.Bucket = []string{}
		}

		// groups first: ids, names, members.
		for gid, group := range tree.Groups {
			if !groupIDRe.MatchString(gid) || len(gid) > 80 {
				return invalid("%s group id %q: must be g- plus an opaque token", treeName, gid)
			}
			if prev, dup := groupIDs[gid]; dup {
				return invalid("group id %q used in both %s and %s trees", gid, prev, treeName)
			}
			groupIDs[gid] = treeName
			totalGroups++
			if group == nil {
				return invalid("%s group %q must be an object", treeName, gid)
			}
			if group.Name == "" || utf8.RuneCountInString(group.Name) > MaxGroupName ||
				strings.ContainsFunc(group.Name, func(r rune) bool { return r < ' ' || r == 0x7f }) {
				return invalid("%s group %q: name must be 1-%d chars, no control characters",
					treeName, gid, MaxGroupName)
			}
			if group.Color != "" &&
				(len(group.Color) > MaxColorToken || !colorTokenRe.MatchString(group.Color)) {
				return invalid("%s group %q: color %q is not a token", treeName, gid, group.Color)
			}
			if group.Entries == nil {
				group.Entries = []string{}
			}
			for i, id := range group.Entries {
				normalized, err := place(treeName,
					fmt.Sprintf("%s group %q", treeName, gid), id)
				if err != nil {
					return err
				}
				group.Entries[i] = normalized
			}
		}

		// pinned: entries + groups interleaved, this tree only.
		pinnedGroups := map[string]bool{}
		for i := range tree.Pinned {
			p := &tree.Pinned[i]
			switch p.Kind {
			case "entry":
				normalized, err := place(treeName, treeName+" pinned", p.ID)
				if err != nil {
					return err
				}
				p.ID = normalized
			case "group":
				if _, ok := tree.Groups[p.ID]; !ok {
					return invalid("%s pinned: group %q does not exist in the %s tree",
						treeName, p.ID, treeName)
				}
				if pinnedGroups[p.ID] {
					return invalid("%s pinned: group %q pinned twice", treeName, p.ID)
				}
				pinnedGroups[p.ID] = true
			default:
				return invalid("%s pinned: kind %q must be \"entry\" or \"group\"",
					treeName, p.Kind)
			}
		}

		// order: this tree's groups + its bucket, each once.
		bucket := bucketToken(treeName)
		seenOrder := map[string]bool{}
		bucketSeen := false
		for _, item := range tree.Order {
			if seenOrder[item] {
				return invalid("%s order: %q appears twice", treeName, item)
			}
			seenOrder[item] = true
			switch {
			case item == bucket:
				bucketSeen = true
			case item == "$rooms" || item == "$dms":
				return invalid("%s order: %q is the other tree's bucket", treeName, item)
			default:
				if _, ok := tree.Groups[item]; !ok {
					return invalid("%s order: %q is not a group in the %s tree",
						treeName, item, treeName)
				}
				if pinnedGroups[item] {
					return invalid("%s group %q is both pinned and in order", treeName, item)
				}
			}
		}
		if !bucketSeen {
			return invalid("%s order: bucket %q missing", treeName, bucket)
		}
		for gid := range tree.Groups {
			if !pinnedGroups[gid] && !seenOrder[gid] {
				return invalid("%s group %q is in neither pinned nor order", treeName, gid)
			}
		}

		// bucket internal order list.
		for i, id := range tree.Bucket {
			normalized, err := place(treeName, treeName+" bucket", id)
			if err != nil {
				return err
			}
			tree.Bucket[i] = normalized
		}
	}

	if totalGroups > MaxGroups {
		return invalid("%d groups, cap is %d", totalGroups, MaxGroups)
	}
	if totalEntries > MaxEntryIDs {
		return invalid("%d entry ids, cap is %d", totalEntries, MaxEntryIDs)
	}
	return nil
}
