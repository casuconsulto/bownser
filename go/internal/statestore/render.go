package statestore

// the render algorithm (STATE-STORE.md): given the layout doc
// (nil = never written) + the daemon's conversation list,
// produce pinned ids, regular ids, and flattened nav order
// (= pinned + regular; collapsed groups are per-client view
// state and contribute their header, not members — that part
// is the client's, fixtures pin the uncollapsed order).
//
// render is tolerant where write-validation is strict: a
// corrupt/hand-edited doc still renders everything the daemon
// reports, and no path interleaves the two types.

import "sort"

// Conversation is the render input: one daemon-reported
// conversation. DM nil = derive from the id's target segment
// (the daemon's own rule).
type Conversation struct {
	ID string `json:"id"`
	DM *bool  `json:"dm,omitempty"`
}

// RenderResult is the flattened render: exact id sequences.
type RenderResult struct {
	Pinned  []string `json:"pinned"`
	Regular []string `json:"regular"`
	Nav     []string `json:"nav"`
}

// Render flattens doc + conversations per the spec algorithm.
// defaultUser resolves legacy ids on both sides.
func Render(doc *Layout, convs []Conversation, defaultUser string) RenderResult {
	// known conversations by normalized id, daemon order kept.
	known := map[string]string{} // id -> tree
	var daemonOrder []string
	for _, c := range convs {
		id := NormalizeEntryID(c.ID, defaultUser)
		if id == "" {
			continue
		}
		if _, dup := known[id]; dup {
			continue
		}
		tree := EntryType(id)
		if c.DM != nil {
			if *c.DM {
				tree = "dms"
			} else {
				tree = "rooms"
			}
		}
		known[id] = tree
		daemonOrder = append(daemonOrder, id)
	}

	result := RenderResult{Pinned: []string{}, Regular: []string{}}
	if doc == nil {
		// default render: rooms bucket, then dms bucket,
		// daemon order within each.
		for _, treeName := range []string{"rooms", "dms"} {
			for _, id := range daemonOrder {
				if known[id] == treeName {
					result.Regular = append(result.Regular, id)
				}
			}
		}
		result.Nav = append([]string{}, result.Regular...)
		return result
	}

	typeOrder := normalizedTypeOrder(doc.TypeOrder)

	// accounted: known ids with a correct-tree home in a group
	// or the pinned list. everything else known lands in its
	// type's bucket by derivation — including ids placed in
	// the wrong tree (that placement is ignored, never
	// interleaved, never unrenderable).
	accounted := map[string]bool{}
	for _, treeName := range []string{"rooms", "dms"} {
		tree := doc.tree(treeName)
		for _, p := range tree.Pinned {
			if p.Kind != "entry" {
				continue
			}
			if id := NormalizeEntryID(p.ID, defaultUser); id != "" && known[id] == treeName {
				accounted[id] = true
			}
		}
		for _, group := range tree.Groups {
			if group == nil {
				continue
			}
			for _, raw := range group.Entries {
				if id := NormalizeEntryID(raw, defaultUser); id != "" && known[id] == treeName {
					accounted[id] = true
				}
			}
		}
	}

	rendered := map[string]bool{}
	emit := func(dst *[]string, treeName, raw string) {
		id := NormalizeEntryID(raw, defaultUser)
		if id == "" || known[id] != treeName || rendered[id] {
			return
		}
		rendered[id] = true
		*dst = append(*dst, id)
	}
	emitGroup := func(dst *[]string, treeName string, group *Group) {
		if group == nil {
			return
		}
		for _, raw := range group.Entries {
			emit(dst, treeName, raw)
		}
	}
	emitBucket := func(dst *[]string, treeName string, tree *Tree) {
		// listed ids first (bucket-list order, known derived
		// members only), then unlisted derived members in
		// daemon order.
		for _, raw := range tree.Bucket {
			id := NormalizeEntryID(raw, defaultUser)
			if id != "" && !accounted[id] {
				emit(dst, treeName, raw)
			}
		}
		for _, id := range daemonOrder {
			if known[id] == treeName && !accounted[id] {
				emit(dst, treeName, id)
			}
		}
	}

	// 1. pinned section, partitioned by type in type_order.
	for _, treeName := range typeOrder {
		tree := doc.tree(treeName)
		for _, p := range tree.Pinned {
			switch p.Kind {
			case "entry":
				emit(&result.Pinned, treeName, p.ID)
			case "group":
				emitGroup(&result.Pinned, treeName, tree.Groups[p.ID])
			}
		}
	}

	// 2/3. regular list: type blocks in type_order, order
	// entries in sequence. groups missing from both pinned
	// and order render at the end of their type block; a
	// missing bucket renders after them (corrupt doc only —
	// write validation requires both).
	for _, treeName := range typeOrder {
		tree := doc.tree(treeName)
		placed := map[string]bool{} // group ids + bucket token
		for _, p := range tree.Pinned {
			if p.Kind == "group" {
				placed[p.ID] = true
			}
		}
		for _, item := range tree.Order {
			if placed[item] {
				continue
			}
			if item == bucketToken(treeName) {
				placed[item] = true
				emitBucket(&result.Regular, treeName, tree)
				continue
			}
			group, ok := tree.Groups[item]
			if !ok {
				continue // unknown order item: skipped, not fatal
			}
			placed[item] = true
			emitGroup(&result.Regular, treeName, group)
		}
		var missing []string
		for gid := range tree.Groups {
			if !placed[gid] {
				missing = append(missing, gid)
			}
		}
		sort.Strings(missing) // deterministic for corrupt docs
		for _, gid := range missing {
			emitGroup(&result.Regular, treeName, tree.Groups[gid])
		}
		if !placed[bucketToken(treeName)] {
			emitBucket(&result.Regular, treeName, tree)
		}
	}

	result.Nav = append(append([]string{}, result.Pinned...), result.Regular...)
	return result
}

func normalizedTypeOrder(order []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, name := range order {
		if (name == "rooms" || name == "dms") && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, name := range []string{"rooms", "dms"} {
		if !seen[name] {
			out = append(out, name)
		}
	}
	return out
}
