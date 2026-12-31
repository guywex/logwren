package assistant

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Models sometimes make up details that look precise. These patterns find the
// ones that can be compared with the query results.
var (
	idPattern     = regexp.MustCompile(`(?i)\b(?:[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}|[0-9a-f]{12,64})\b`)
	datePattern   = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}\b`)
	timePattern   = regexp.MustCompile(`\b\d{1,2}:\d{2}(?::\d{2}(?:\.\d+)?)?\b`)
	numberPattern = regexp.MustCompile(`\d+(?:,\d{3})+(?:\.\d+)?|\d+(?:\.\d+)?`)
)

// Smaller whole numbers are usually counts of things in the answer itself.
const minCheckedNumber = 10

// unsupported returns the IDs, dates, times and numbers in answer that are
// neither in evidence nor, except for IDs, in the model's own queries.
//
// It cannot tell a wrong number from one that the model calculated, and it finds
// no false claims in words. So its result is a hint for the reader.
func unsupported(answer, evidence, queries string) []string {
	var found []string
	report := func(text string) {
		if !slices.Contains(found, text) {
			found = append(found, text)
		}
	}
	// Each step blanks what it handled, so that the next one does not see the
	// digits of an ID as a number.
	evidence = strings.ToLower(evidence)
	all := evidence + "\n" + strings.ToLower(queries)
	answer = blank(idPattern, answer, func(id string) {
		if strings.ContainsAny(id, "0123456789") && !strings.Contains(evidence, strings.ToLower(id)) {
			report(id)
		}
	})
	for _, pattern := range []*regexp.Regexp{datePattern, timePattern} {
		answer = blank(pattern, answer, func(text string) {
			if !strings.Contains(all, text) {
				report(text)
			}
		})
		all = blank(pattern, all, func(string) {})
	}
	all = blank(idPattern, all, func(string) {})

	var known []float64
	for _, text := range numberPattern.FindAllString(all, -1) {
		known = append(known, parseNumber(text))
	}
	for _, at := range numberPattern.FindAllStringIndex(answer, -1) {
		text := answer[at[0]:at[1]]
		before, _ := utf8.DecodeLastRuneInString(answer[:at[0]])
		if unicode.IsLetter(before) || strings.ContainsRune("_-./", before) {
			continue // part of a name or version, such as p95 or v1.2.3
		}
		n := parseNumber(text)
		percent := strings.HasPrefix(strings.TrimLeft(answer[at[1]:], " "), "%")
		if n < minCheckedNumber && n == math.Trunc(n) && !percent {
			continue
		}
		if !slices.ContainsFunc(known, func(k float64) bool { return sameNumber(text, n, percent, k) }) {
			if percent {
				text += "%"
			}
			report(text)
		}
	}
	return found
}

func blank(pattern *regexp.Regexp, text string, handle func(string)) string {
	return pattern.ReplaceAllStringFunc(text, func(match string) string {
		handle(match)
		return " "
	})
}

func parseNumber(text string) float64 {
	n, err := strconv.ParseFloat(strings.ReplaceAll(text, ",", ""), 64)
	if err != nil {
		return math.NaN() // too large, and equal to nothing
	}
	return n
}

// sameNumber reports whether text, with the value n, is known after rounding, or
// after a change from a fraction to percent or from milliseconds to seconds.
func sameNumber(text string, n float64, percent bool, known float64) bool {
	otherUnit := 0.001
	if percent {
		otherUnit = 100
	}
	decimals := 0
	if _, fraction, ok := strings.Cut(text, "."); ok {
		decimals = len(fraction)
	}
	precision := math.Pow10(-decimals)
	for _, scale := range []float64{1, otherUnit} {
		if math.Abs(known*scale-n) <= precision/2*1.0001 {
			return true
		}
	}
	return false
}
