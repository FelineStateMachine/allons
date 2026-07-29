package codegen

import (
	"strings"
	"unicode"
)

// Naming is mechanical on purpose. Every identifier the generator invents —
// table, column, side table, package, Go accessor — is a pure function of the
// author's Go name, so a reader can predict the generated name without
// consulting the generator, and two people typing the same struct get the same
// database.

// snake converts a Go identifier to snake_case, treating a run of capitals as
// one word so that ID becomes id rather than i_d and HTTPServer becomes
// http_server rather than h_t_t_p_server.
func snake(s string) string {
	runes := []rune(s)
	var b strings.Builder
	for i, r := range runes {
		if i > 0 && unicode.IsUpper(r) {
			prev := runes[i-1]
			// A boundary is either lower→upper (endOf|Word) or the last capital
			// of a run that starts a new word (HTTP|Server).
			nextIsLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if !unicode.IsUpper(prev) || nextIsLower {
				b.WriteByte('_')
			}
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// lowerCamel converts a Go identifier to the unexported spelling used for the
// read type's hidden fields: ID → id, CreatedAt → createdAt, URLPath → urlPath.
func lowerCamel(s string) string {
	runes := []rune(s)
	if len(runes) == 0 {
		return s
	}
	// Lowercase the leading run of capitals, but leave the capital that starts
	// the next word alone.
	i := 0
	for i < len(runes) && unicode.IsUpper(runes[i]) {
		i++
	}
	if i > 1 && i < len(runes) {
		i-- // the last capital belongs to the following word
	}
	for j := 0; j < i; j++ {
		runes[j] = unicode.ToLower(runes[j])
	}
	out := string(runes)
	if goKeywords[out] {
		return out + "_"
	}
	return out
}

var goKeywords = map[string]bool{
	"break": true, "case": true, "chan": true, "const": true, "continue": true,
	"default": true, "defer": true, "else": true, "fallthrough": true, "for": true,
	"func": true, "go": true, "goto": true, "if": true, "import": true,
	"interface": true, "map": true, "package": true, "range": true, "return": true,
	"select": true, "struct": true, "switch": true, "type": true, "var": true,
}

// pluralize applies the generator's default table-naming rule to an already
// snake_cased noun. The rule is deliberately small and documented rather than
// clever — an irregular plural is one `+allons:model table=…` away, and a
// dictionary would make the generated name unpredictable:
//
//	ends in s, x, z, ch, sh      → +es      box → boxes, dish → dishes
//	ends in consonant + y        → -y +ies  entry → entries
//	anything else                → +s       note → notes
func pluralize(s string) string {
	if s == "" {
		return s
	}
	switch {
	case strings.HasSuffix(s, "s"), strings.HasSuffix(s, "x"), strings.HasSuffix(s, "z"),
		strings.HasSuffix(s, "ch"), strings.HasSuffix(s, "sh"):
		return s + "es"
	case strings.HasSuffix(s, "y") && len(s) >= 2 && !isVowel(rune(s[len(s)-2])):
		return s[:len(s)-1] + "ies"
	default:
		return s + "s"
	}
}

func isVowel(r rune) bool { return strings.ContainsRune("aeiou", r) }

// identifier sanitises an arbitrary string — a migration name typed at the CLI —
// into the lower_snake form migration filenames use.
func identifier(s string) string {
	var b strings.Builder
	lastUnderscore := true // suppress a leading underscore
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(unicode.ToLower(r))
			lastUnderscore = false
		case !lastUnderscore:
			b.WriteByte('_')
			lastUnderscore = true
		}
	}
	return strings.Trim(b.String(), "_")
}
