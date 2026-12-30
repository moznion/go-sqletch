package a

import (
	"fmt"
	"io"
	"maps"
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
