package a

import (
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
)

type rec struct {
	n    int
	seen bool
}

type holder struct {
	names []string
	byKey map[string][]string
}

func sink(string) {}

// ---- accepted: the result does not depend on the order ----

func sortedAfter(m map[string]int) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedAfterField(h *holder, m map[string]int) {
	for k := range m {
		if k != "" {
			h.names = append(h.names, k)
		}
	}
	slices.SortFunc(h.names, strings.Compare)
}

func sortedAfterOuterLoop(ms []map[string]int) []string {
	var keys []string
	for _, m := range ms {
		for k := range m {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

func intoMap(m map[string]int) map[string]bool {
	out := map[string]bool{}
	for k, v := range m {
		if v > 0 {
			out[k] = true
		} else {
			delete(out, k)
		}
	}
	return out
}

func counters(m map[string]int) (n, sum int, any bool, hi int) {
	for _, v := range m {
		n++
		sum += v
		any = any || v > 3
		if v > hi {
			hi = v
		}
		hi = max(hi, v)
	}
	return
}

func flag(m map[string]int) bool {
	found := false
	for _, v := range m {
		if v < 0 {
			found = true
			continue
		}
	}
	return found
}

func exists(m map[string]int, outer string) (string, bool) {
	for k := range m {
		if strings.HasPrefix(k, "x") {
			return outer, true
		}
	}
	return "", false
}

func perKey(m map[string]*rec, byKey map[string][]string) {
	for k, r := range m {
		r.n++
		r.seen = true
		local := []string{k}
		local = append(local, k)
		slices.Sort(local)
	}
	for k := range byKey {
		slices.Sort(byKey[k])
	}
}

func nestedBreak(m map[string][]int) int {
	n := 0
	for _, vs := range m {
		for _, v := range vs {
			if v == 0 {
				break
			}
			n++
		}
		switch {
		case len(vs) > 3:
			break
		}
	}
	return n
}

func marked(m map[string]int) {
	//maporder:ok the sink is a set
	for k := range m {
		sink(k)
	}
	for k := range m { //maporder:ok the sink is a set
		sink(k)
	}
}

func sortedIter(m map[string]int) {
	for _, k := range slices.Sorted(maps.Keys(m)) {
		sink(k)
	}
}

// ---- reported ----

func unsorted(m map[string]int) []string {
	var keys []string
	for k := range m { // want `range over map m: appends to keys, which this function does not sort afterwards`
		keys = append(keys, k)
	}
	return keys
}

func sortedBefore(m map[string]int) []string {
	var keys []string
	sort.Strings(keys)
	for k := range m { // want `appends to keys, which this function does not sort afterwards`
		keys = append(keys, k)
	}
	return keys
}

func otherSorted(m map[string]int) []string {
	var keys, other []string
	for k := range m { // want `appends to keys, which this function does not sort afterwards`
		keys = append(keys, k)
	}
	sort.Strings(other)
	return keys
}

func printed(m map[string]int) {
	for k, v := range m { // want `range over map m: calls fmt.Println for its effect`
		fmt.Println(k, v)
	}
}

func built(m map[string]int) string {
	var b strings.Builder
	for k := range m { // want `calls b.WriteString for its effect`
		b.WriteString(k)
	}
	return b.String()
}

func writtenInAssignment(m map[string]int, w io.Writer) {
	for k := range m { // want `range over map m: writes to w`
		_, _ = fmt.Fprintln(w, k)
	}
}

func writtenInCondition(m map[string]int) string {
	var b strings.Builder
	for k := range m { // want `writes to b`
		if _, err := b.WriteString(k); err != nil {
			continue
		}
	}
	return b.String()
}

func writtenPerElement(m map[string]int) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		var b strings.Builder
		_, _ = fmt.Fprintf(&b, "%s=%d", k, v)
		out[k] = b.String()
	}
	return out
}

func concat(m map[string]int) string {
	s := ""
	for k := range m { // want `assigns s`
		s += k
	}
	return s
}

func last(m map[string]int) string {
	var l string
	for k := range m { // want `assigns l`
		l = k
	}
	return l
}

func firstKey(m map[string]int) string {
	for k := range m { // want `returns a value that depends on the element reached first`
		return k
	}
	return ""
}

func firstErr(m map[string]int) error {
	for k, v := range m { // want `returns a value that depends on the element reached first`
		if v < 0 {
			return fmt.Errorf("bad %s", k)
		}
	}
	return nil
}

func broken(m map[string]int) int {
	n := 0
	for range m { // want `leaves the loop with break`
		n++
		if n > 2 {
			break
		}
	}
	return n
}

func closure(m map[string]int) {
	report := func(string) {}
	for k := range m { // want `calls report for its effect`
		report(k)
	}
}

func method(m map[string]*strings.Builder) {
	for k, b := range m { // want `calls b.WriteString for its effect`
		b.WriteString(k)
	}
}

func sortsOuter(m map[string]int, outer []string) {
	for range m { // want `calls slices.Sort for its effect`
		slices.Sort(outer)
	}
}

func floats(m map[string]float64) float64 {
	var sum float64
	for _, v := range m { // want `assigns sum`
		sum += v
	}
	return sum
}

func sent(m map[string]int, ch chan string) {
	for k := range m { // want `sends on a channel`
		ch <- k
	}
}

func iterKeys(m map[string]int) {
	for k := range maps.Keys(m) { // want `range over map maps.Keys\(m\): calls sink for its effect`
		sink(k)
	}
}

func nested(m map[string]map[string]int) {
	for _, inner := range m { // want `calls sink for its effect`
		for k := range inner { // want `calls sink for its effect`
			sink(k)
		}
	}
}

// ---- an element of an output map ----

func groupedByLoopKey(m map[string][]string) map[string][]string {
	out := map[string][]string{}
	for k, vs := range m {
		out[k] = append(out[k], vs...)
	}
	return out
}

func groupedByRewrittenKey(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m { // want `assigns out\[k\]`
		k = strings.TrimSpace(k)
		out[k] += v
	}
	return out
}

func groupedByKeyThroughPointer(m map[string][]string) map[string][]string {
	out := map[string][]string{}
	for k, vs := range m { // want `appends to the map element out\[k\], which several elements can share`
		p := &k
		*p = ""
		out[k] = append(out[k], vs...)
	}
	return out
}

func appendedThroughTemporary(m map[string]int) map[string][]string {
	out := map[string][]string{}
	for k := range m { // want `appends to the map element out\["shared"\], which several elements can share`
		prev := out["shared"]
		out["shared"] = append(prev, k)
	}
	return out
}

func appendedThroughLookup(m map[string]string) map[string][]string {
	out := map[string][]string{}
	for k, v := range m { // want `appends to the map element out\[v\], which several elements can share`
		prev, ok := out[v]
		if !ok {
			prev = nil
		}
		out[v] = append(prev, k)
	}
	return out
}

func appendedThroughTwoTemporaries(m map[string]string) map[string][]string {
	out := map[string][]string{}
	for k, v := range m { // want `appends to the map element out\[v\], which several elements can share`
		var prev = out[v]
		next := prev
		out[v] = append(next, k)
	}
	return out
}

func concatThroughTemporary(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m { // want `assigns out\[v\]`
		prev := out[v]
		out[v] = prev + k
	}
	return out
}

func appendedAtLoopKeyThroughTemporary(m map[string][]string) map[string][]string {
	out := map[string][]string{}
	for k, vs := range m {
		prev := out[k]
		out[k] = append(prev, vs...)
	}
	return out
}

func replacedByIndependentValue(m map[string]string, other map[string][]string) map[string][]string {
	out := map[string][]string{}
	for k, v := range m {
		fromOther := other[v]
		out[v] = fromOther
		out["shared"] = []string{}
		out[k+v] = append([]string{}, k)
	}
	return out
}

func rangedMapAtRewrittenKey(m map[string]string) {
	for k, v := range m { // want `assigns m\[k\]`
		k = strings.TrimSpace(k)
		m[k] += v
	}
}

func keyAssignedByNestedRange(m map[string]string, others map[string]int) map[string][]string {
	out := map[string][]string{}
	for k, v := range m { // want `appends to the map element out\[k\], which several elements can share`
		for k = range others {
			_ = k
		}
		out[k] = append(out[k], v)
	}
	return out
}

func countedByOtherKey(m map[string]string) map[string]int {
	out := map[string]int{}
	for _, v := range m {
		out[v]++
		out[v] += 2
	}
	return out
}

func groupedByOtherKey(m map[string]string) map[string][]string {
	out := map[string][]string{}
	for k, v := range m { // want `appends to the map element out\[v\], which several elements can share`
		out[v] = append(out[v], k)
	}
	return out
}

func groupedInNestedLoop(m map[string][]string) map[string][]string {
	out := map[string][]string{}
	for k, vs := range m { // want `appends to the map element out\[v\], which several elements can share`
		for _, v := range vs {
			out[v] = append(out[v], k)
		}
	}
	return out
}

func concatIntoElement(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m { // want `assigns out\[v\]`
		out[v] += k
	}
	return out
}

func concatIntoElementLong(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m { // want `assigns out\[v\]`
		out[v] = out[v] + k
	}
	return out
}

// ---- a call that sorts ----

func search(xs []string, x string) int { return sort.SearchStrings(xs, x) }

func resorted(xs []string) []string { return xs }

func sortNames(xs []string) { sort.Strings(xs) }

func notSortedBySearch(m map[string]int) []string {
	var keys []string
	for k := range m { // want `appends to keys, which this function does not sort afterwards`
		keys = append(keys, k)
	}
	_ = sort.SearchStrings(keys, "a")
	return keys
}

func notSortedByIsSorted(m map[string]int) []string {
	var keys []string
	for k := range m { // want `appends to keys, which this function does not sort afterwards`
		keys = append(keys, k)
	}
	_ = slices.IsSorted(keys)
	return keys
}

func notSortedByNameInside(m map[string]int) []string {
	var keys []string
	for k := range m { // want `appends to keys, which this function does not sort afterwards`
		keys = append(keys, k)
	}
	return resorted(keys)
}

func sortedByOwnHelper(m map[string]int) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sortNames(keys)
	return keys
}

func sortedStable(m map[string]int) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.SliceStable(keys, func(i, j int) bool { return keys[i] < keys[j] })
	return keys
}

// ---- a variable of the loop that names a value outside it ----

func aliasPointer(m map[string]int, h *holder) {
	for k := range m { // want `appends to p.names, which this function does not sort afterwards`
		p := h
		p.names = append(p.names, k)
	}
}

func aliasAddress(m map[string]int) string {
	last := ""
	for k := range m { // want `assigns \*p`
		p := &last
		*p = k
	}
	return last
}

func aliasWriter(m map[string]int, w io.Writer) {
	for k := range m { // want `writes to out`
		out := w
		_, _ = io.WriteString(out, k)
	}
}

func aliasBuilder(m map[string]int) string {
	var b strings.Builder
	for k := range m { // want `writes to p`
		p := &b
		_, _ = p.WriteString(k)
	}
	return b.String()
}

func aliasOfAlias(m map[string]int, h *holder) {
	for k := range m { // want `appends to q.names, which this function does not sort afterwards`
		p := h
		q := p
		q.names = append(q.names, k)
	}
}

func aliasDeclared(m map[string]int, h *holder) {
	for k := range m { // want `appends to p.names, which this function does not sort afterwards`
		var p = h
		p.names = append(p.names, k)
	}
}

func aliasSlice(m map[string]int, xs []string) {
	for k := range m { // want `assigns s\[0\]`
		s := xs
		s[0] = k
	}
}

func aliasAsserted(m map[string]int, v any) {
	for k := range m { // want `appends to p.names, which this function does not sort afterwards`
		p := v.(*holder)
		p.names = append(p.names, k)
	}
}

func aliasAssertedOK(m map[string]int, v any) {
	for k := range m { // want `appends to p.names, which this function does not sort afterwards`
		p, ok := v.(*holder)
		if ok {
			p.names = append(p.names, k)
		}
	}
}

func aliasLookedUp(m map[string]int, hs map[string]*holder) {
	for k := range m { // want `appends to p.names, which this function does not sort afterwards`
		p, ok := hs["x"]
		if ok {
			p.names = append(p.names, k)
		}
	}
}

func groupedParenthesized(m map[string]string) map[string][]string {
	out := map[string][]string{}
	for k, v := range m { // want `appends to the map element out\[v\], which several elements can share`
		out[v] = (append(out[v], k))
	}
	sort.Strings(out["x"])
	return out
}

func copyOfStruct(m map[string]int, h holder) {
	for k := range m {
		c := h
		c.names = nil
		_ = c
		_ = k
	}
}

func elementPointer(m map[string]*rec) {
	for k, r := range m {
		p := m[k]
		p.seen = true
		r.n++
	}
}

// ---- the mark itself is checked ----

func markNoReason(m map[string]int) {
	//maporder:ok
	for k := range m { // want `//maporder:ok needs a reason`
		sink(k)
	}
}

func markUnneeded(m map[string]int) int {
	n := 0
	//maporder:ok not needed
	for range m { // want `//maporder:ok marks a loop that needs no mark`
		n++
	}
	return n
}

func markNotALoop(s []string) {
	//maporder:ok nothing here // want `//maporder:ok is not on a range over a map`
	for _, k := range s {
		sink(k)
	}
}

func markOnOtherStatement(m map[string]int) {
	n := 0             //maporder:ok belongs to nothing // want `//maporder:ok is not on a range over a map`
	for k := range m { // want `calls sink for its effect`
		sink(k)
	}
	_ = n
}

func markOfEnclosingLoop(m map[string]map[string]int) {
	for _, inner := range m { //maporder:ok the sink is a set
		for k := range inner { // want `calls sink for its effect`
			sink(k)
		}
	}
}

type structKey struct {
	ID   int
	Tags [2]string
}

func (k *structKey) reset() { k.ID = 0 }

func (k structKey) id() int { return k.ID }

func keyFieldRewritten(m map[structKey]string) map[structKey][]string {
	out := map[structKey][]string{}
	for k, v := range m { // want `appends to the map element out\[k\], which several elements can share`
		k.ID = 0
		out[k] = append(out[k], v)
	}
	return out
}

func keyArrayElementRewritten(m map[structKey]string) map[structKey][]string {
	out := map[structKey][]string{}
	for k, v := range m { // want `appends to the map element out\[k\], which several elements can share`
		k.Tags[0] = ""
		out[k] = append(out[k], v)
	}
	return out
}

func keyFieldIncremented(m map[structKey]string) map[structKey]string {
	out := map[structKey]string{}
	for k, v := range m { // want `assigns out\[k\]`
		k.ID++
		out[k] += v
	}
	return out
}

func keyResetByPointerMethod(m map[structKey]string) map[structKey][]string {
	out := map[structKey][]string{}
	for k, v := range m { // want `calls k.reset for its effect`
		k.reset()
		out[k] = append(out[k], v)
	}
	return out
}

func keyArraySliced(m map[structKey]string) map[structKey][]string {
	out := map[structKey][]string{}
	for k, v := range m { // want `appends to the map element out\[k\], which several elements can share`
		clear(k.Tags[:])
		out[k] = append(out[k], v)
	}
	return out
}

func structKeyLeftIntact(m map[structKey]string) map[structKey][]string {
	out := map[structKey][]string{}
	for k, v := range m {
		id := k.ID
		tag := k.Tags[0]
		_, _, _ = id, tag, k.id()
		out[k] = append(out[k], v)
	}
	return out
}

func appendedThroughMapAlias(m map[string]int) map[string][]string {
	out := map[string][]string{}
	for k := range m { // want `appends to the map element out\["shared"\], which several elements can share`
		dst := out
		prev := dst["shared"]
		out["shared"] = append(prev, k)
	}
	return out
}

func appendedThroughMapAliasOfTheFunction(m map[string]int) map[string][]string {
	out := map[string][]string{}
	var dst = out
	for k := range m { // want `appends to the map element out\["shared"\], which several elements can share`
		prev := dst["shared"]
		out["shared"] = append(prev, k)
	}
	return out
}

func appendedToEntryReadThroughMapAlias(m map[string]int) map[string][]string {
	out := map[string][]string{}
	dst := out
	for k := range m { // want `appends to the map element out\["shared"\], which several elements can share`
		out["shared"] = append(dst["shared"], k)
	}
	return out
}

func readThroughAliasOfAnotherMap(m map[string]string, other map[string][]string) map[string][]string {
	out := map[string][]string{}
	for _, v := range m {
		src := other
		prev := src[v]
		out[v] = prev
		out["shared"] = src["shared"]
	}
	return out
}

func sortedThroughStringSlice(m map[string]int) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.Sort(sort.StringSlice(keys))
	return keys
}

func sortedInReverse(m map[string]int) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(keys)))
	return keys
}

func sortedByMethod(m map[string]int) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.StringSlice(keys).Sort()
	return keys
}

func elementSortedByMethod(m map[string][]string) {
	for _, v := range m {
		sort.Sort(sort.Reverse(sort.StringSlice(v)))
		sort.StringSlice(v).Sort()
	}
}

func sharedSortedByMethod(m map[string]int, shared []string) {
	for range m { // want `calls sort.StringSlice\(shared\).Sort for its effect`
		sort.StringSlice(shared).Sort()
	}
}

func sortedCopyOnly(m map[string]int) []string {
	var keys []string
	for k := range m { // want `appends to keys, which this function does not sort afterwards`
		keys = append(keys, k)
	}
	sort.Strings(append([]string(nil), keys...))
	return keys
}

func ownEntryOfAnotherMapSorted(m, out map[string][]string) {
	for k, vs := range m {
		s := out[k]
		s = append(s, vs...)
		sort.Strings(s)
		out[k] = s
	}
}

func ownEntryOfAnotherMapChanged(m map[string]int, recs map[string]*rec) {
	for k, n := range m {
		p := recs[k]
		p.n = n
	}
}

func entryAtChangedKeyChanged(m map[string]int, recs map[string]*rec) {
	for k, n := range m { // want `assigns p.n`
		k = strings.ToLower(k)
		p := recs[k]
		p.n = n
	}
}

func entryAtValueChanged(m map[string]string, hs map[string]*holder) {
	for k, v := range m { // want `appends to p.names, which this function does not sort afterwards`
		p := hs[v]
		p.names = append(p.names, k)
	}
}

func twoVariablesOfOneName(m, a, b map[string]string) {
	func() { cur := a; _ = cur }()
	func() { cur := b; _ = cur }()
	for _, v := range m {
		b[v] = strings.TrimSpace(a[v])
	}
}

func oneVariableForTwoMaps(m, a, b map[string]string) {
	cur := a
	_ = cur
	cur = b
	_ = cur
	for _, v := range m {
		b[v] = strings.TrimSpace(a[v])
	}
}

func appendedThroughVariableForTwoMaps(m map[string]int, a, b map[string][]string) {
	cur := a
	cur = b
	for k := range m { // want `appends to the map element b\["shared"\], which several elements can share`
		b["shared"] = append(cur["shared"], k)
	}
}

func appendedAtRepeatedValue(m map[string]string) map[string][]int {
	out := map[string][]int{}
	i := 0
	for v := range maps.Values(m) { // want `appends to the map element out\[v\], which several elements can share`
		out[v] = append(out[v], i)
		i++
	}
	return out
}

func appendedAtKeyOfIterator(m map[string]string) map[string][]string {
	out := map[string][]string{}
	for k, v := range maps.All(m) {
		out[k] = append(out[k], v)
	}
	return out
}

func appendedThroughCopiedIndex(m map[string]string) map[string][]string {
	out := map[string][]string{}
	for k, v := range m { // want `appends to the map element out\[x\], which several elements can share`
		x := v
		out[x] = append(out[v], k)
	}
	return out
}

func appendedThroughTwoCopiesOfTheIndex(m map[string]string) map[string][]string {
	out := map[string][]string{}
	for k, v := range m { // want `appends to the map element out\[x\], which several elements can share`
		x := v
		y := x
		z := v
		_ = y
		out[x] = append(out[z], k)
	}
	return out
}

func appendedThroughCopiedLiteral(m map[string]int) map[string][]string {
	out := map[string][]string{}
	for k := range m { // want `appends to the map element out\["shared"\], which several elements can share`
		x := "shared"
		out["shared"] = append(out[x], k)
	}
	return out
}

func changedThroughVarWithOk(m map[string]int, hs map[string]*holder) {
	for k := range m { // want `appends to p.names, which this function does not sort afterwards`
		var p, ok = hs["shared"]
		if ok {
			p.names = append(p.names, k)
		}
	}
}

func appendedThroughMapTakenWithOk(m map[string]int, all map[string]map[string][]string) {
	dst, ok := all["x"]
	_ = ok
	for k := range m { // want `appends to the map element all\["x"\]\["shared"\], which several elements can share`
		all["x"]["shared"] = append(dst["shared"], k)
	}
}

type node struct {
	parent   *node
	children []string
}

func sharedObjectOfAnEntry(m map[string]int, nodes map[string]*node) {
	for k := range m { // want `appends to p.children, which this function does not sort afterwards`
		p := nodes[k].parent
		p.children = append(p.children, k)
	}
}

func sharedElementOfAnEntry(m map[string]int, recs map[string][]*holder) {
	for k := range m { // want `appends to p.names, which this function does not sort afterwards`
		p := recs[k][0]
		p.names = append(p.names, k)
	}
}

func oneObjectPutInEveryEntry(m map[string]int, recs map[string]*holder, h *holder) {
	for k := range m { // want `appends to p.names, which this function does not sort afterwards`
		recs[k] = h
		p := recs[k]
		p.names = append(p.names, k)
	}
}

func newObjectPutInEveryEntry(m map[string]int, recs map[string]*holder) {
	for k := range m {
		recs[k] = &holder{}
		p := recs[k]
		p.names = append(p.names, k)
	}
}

type tagKey struct{ Tags [2]string }

func (k *tagKey) SortTags() {}
func (k tagKey) id() string { return k.Tags[0] }

func keySortedByItsMethod(m map[tagKey]string) map[tagKey][]string {
	out := map[tagKey][]string{}
	for k, v := range m { // want `appends to the map element out\[k\], which several elements can share`
		k.SortTags()
		out[k] = append(out[k], v)
	}
	return out
}

func keyReadByItsMethod(m map[tagKey]string) map[tagKey][]string {
	out := map[tagKey][]string{}
	for k, v := range m {
		id := k.id()
		out[k] = append(out[k], v+id)
	}
	return out
}

type nameList []string

func (n nameList) Sorted() nameList { return slices.Sorted(slices.Values(n)) }
func (n nameList) sort()            { sort.Strings(n) }

func sortedCopyOfTheReceiver(m map[string]int) nameList {
	var keys nameList
	for k := range m { // want `appends to keys, which this function does not sort afterwards`
		keys = append(keys, k)
	}
	fmt.Println(keys.Sorted())
	return keys
}

func sortedByItsOwnMethod(m map[string]int) nameList {
	var keys nameList
	for k := range m {
		keys = append(keys, k)
	}
	keys.sort()
	return keys
}

func writesToPackageVariable(m map[string]int) {
	for k := range m { // want `writes to w`
		w := os.Stdout
		_, _ = fmt.Fprintln(w, k)
	}
}

func elementBehindAssertion(m map[string]any) {
	for k, v := range m {
		p := v.(*holder)
		p.names = append(p.names, k)
	}
}

func sharedBehindAssertion(m map[string]int, h any) {
	for k := range m { // want `appends to p.names, which this function does not sort afterwards`
		p := h.(*holder)
		p.names = append(p.names, k)
	}
}

func sortedUnderAnotherName(m map[string]int, h *holder) {
	for k := range m {
		p := h
		p.names = append(p.names, k)
	}
	sort.Strings(h.names)
}

func otherObjectSorted(m map[string]int, h, other *holder) {
	p := h
	if len(m) > 1 {
		p = other
	}
	for k := range m { // want `appends to p.names, which this function does not sort afterwards`
		p.names = append(p.names, k)
	}
	sort.Strings(h.names)
}

func earlierCopyOfTheSliceSorted(m map[string]int, keys []string) []string {
	before := keys
	for k := range m { // want `appends to keys, which this function does not sort afterwards`
		keys = append(keys, k)
	}
	sort.Strings(before)
	return keys
}

func earlierCopyOfTheStructSorted(m map[string]int, h holder) holder {
	before := h
	for k := range m { // want `appends to h.names, which this function does not sort afterwards`
		h.names = append(h.names, k)
	}
	sort.Strings(before.names)
	return h
}

func appendedThroughAliasOfTheOuterMap(m map[string]int, all map[string]map[string][]string) {
	groups := all
	out := groups["x"]
	for k := range m { // want `appends to the map element out\["a"\], which several elements can share`
		out["a"] = append(all["x"]["a"], k)
	}
}

func appendedThroughPointerToTheMap(m map[string]int) map[string][]string {
	out := map[string][]string{}
	p := &out
	for k := range m { // want `appends to the map element out\["shared"\], which several elements can share`
		prev := (*p)["shared"]
		out["shared"] = append(prev, k)
	}
	return out
}
