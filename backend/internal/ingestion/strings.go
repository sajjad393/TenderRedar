package ingestion

import (
	"strings"
	"unicode"
)

// titleStopwords are words that appear in almost every Pakistani tender title
// and therefore carry no discriminating power for dedup.
var titleStopwords = map[string]bool{
	"a": true, "an": true, "and": true, "the": true, "of": true, "for": true,
	"in": true, "on": true, "at": true, "to": true, "by": true, "with": true,
	"from": true, "as": true, "is": true, "are": true, "be": true, "under": true,
	"notice": true, "tender": true, "tenders": true, "inviting": true, "invitation": true,
}

// Tokens lowercases and splits text into alphanumeric tokens, dropping the
// stopwords above. Urdu is tokenised on whitespace, which is exact for Urdu.
func Tokens(s string) []string {
	s = strings.ToLower(s)
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	out := make([]string, 0, len(fields))
	seen := map[string]bool{}
	for _, f := range fields {
		if titleStopwords[f] || len(f) < 2 {
			continue
		}
		if seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	return out
}

// TitleSimilarity scores two titles between 0 and 1. It blends Jaccard
// (symmetric overlap) with containment (a short corrigendum title that quotes
// the original in full should still score high) and gives numeric tokens extra
// weight because they are usually reference numbers or years.
func TitleSimilarity(a, b string) float64 {
	ta, tb := Tokens(a), Tokens(b)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	setA := map[string]bool{}
	for _, t := range ta {
		setA[t] = true
	}
	setB := map[string]bool{}
	for _, t := range tb {
		setB[t] = true
	}

	// Weighted overlap: digits count double.
	weight := func(t string) float64 {
		if strings.IndexFunc(t, unicode.IsDigit) >= 0 {
			return 2
		}
		return 1
	}

	var inter, union, onlyA float64
	for t := range setA {
		union += weight(t)
		if setB[t] {
			inter += weight(t)
		} else {
			onlyA += weight(t)
		}
	}
	for t := range setB {
		if !setA[t] {
			union += weight(t)
		}
	}
	if union == 0 {
		return 0
	}
	if inter == 0 {
		// No shared token at all: never let the containment term manufacture a
		// non-zero score.
		return 0
	}
	jaccard := inter / union
	containment := 1.0
	if onlyA > 0 {
		containment = inter / (inter + onlyA)
	}
	return 0.6*jaccard + 0.4*containment
}

// WordOverlap is the share of the shorter name's words that appear in the
// longer one. Used to stop pg_trgm from merging two similarly spelled but
// different organisations.
func WordOverlap(a, b string) float64 {
	ta, tb := Tokens(a), Tokens(b)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	set := map[string]bool{}
	for _, t := range tb {
		set[t] = true
	}
	inter := 0
	for _, t := range ta {
		if set[t] {
			inter++
		}
	}
	shorter := len(ta)
	if len(tb) < shorter {
		shorter = len(tb)
	}
	return float64(inter) / float64(shorter)
}
