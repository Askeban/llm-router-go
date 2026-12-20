package gateway

import "strings"

const maxScoreBytes = 4096

type stemWeight struct {
	stem   string
	weight float64
}

// Ordered static slice — zero maps, zero regexes, deterministic evaluation.
var engineeringStems = []stemWeight{
	{"architect", 1.2},
	{"consensus", 1.2},
	{"lock-free", 1.2},
	{"distributed", 1.0},
	{"concurren", 1.0},
	{"deadlock", 1.0},
	{"race condition", 1.1},
	{"formal", 0.9},
	{"invariant", 0.9},
	{"theorem", 0.9},
	{"proof", 0.8},
	{"algorithm", 0.8},
	{"compiler", 1.0},
	{"kernel", 1.0},
	{"security audit", 1.1},
	{"exploit", 1.0},
	{"vulnerability", 0.9},
	{"benchmark", 0.6},
	{"optimiz", 0.7},
	{"refactor", 0.7},
	{"debug", 0.8},
	{"migrate", 0.6},
	{"rust", 0.5},
	{"golang", 0.5},
	{"kubernetes", 0.6},
	{"sql", 0.4},
	{"prove", 0.7},
	{"derive", 0.7},
	{"analyze", 0.5},
	{"compare", 0.4},
	{"raft", 0.8},
}

var errorMarkers = []string{
	"panic:",
	"traceback",
	"segfault",
	"exception",
	"fatal error",
}

// ScorePrompt computes a deterministic, zero-regex complexity score in ~1µs.
// It performs a single ASCII-lowercased copy (capped at 4KB) and evaluates
// structural code/math cues plus high-signal engineering stems with NO short-prompt penalty.
func ScorePrompt(prompt string) (score float64, confidence float64, reason string) {
	if prompt == "" {
		return 0, 0.85, "simple"
	}

	n := len(prompt)
	if n > maxScoreBytes {
		n = maxScoreBytes
	}

	// Single stack-allocated buffer for ASCII lowercasing + structural scan (0 heap allocs).
	var buf [maxScoreBytes]byte
	var backticks, braces, colons, arrows int
	var hasBigO bool

	for i := 0; i < n; i++ {
		c := prompt[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf[i] = c

		switch c {
		case '`':
			backticks++
		case '{', '}':
			braces++
		case ':':
			if i+1 < n && prompt[i+1] == ':' {
				colons++
			}
		case '-', '=':
			if i+1 < n && prompt[i+1] == '>' {
				arrows++
			}
		case '(':
			if i > 0 && (prompt[i-1] == 'O' || prompt[i-1] == 'o') {
				hasBigO = true
			}
		}
	}

	lower := string(buf[:n])

	hasCodeStruct := backticks >= 3 || braces >= 4 || colons >= 2 || arrows >= 2
	hasError := false
	for _, em := range errorMarkers {
		if strings.Contains(lower, em) {
			hasError = true
			break
		}
	}

	if hasCodeStruct {
		score += 1.2
	}
	if hasError {
		score += 1.0
	}
	if hasBigO {
		score += 0.6
	}

	hits := 0
	for _, sw := range engineeringStems {
		if strings.Contains(lower, sw.stem) {
			score += sw.weight
			hits++
		}
	}

	// Cap pure prose stem inflation slightly while preserving strong engineering signals.
	if score > 4.5 {
		score = 4.5
	}

	switch {
	case hasCodeStruct || hasError || hits >= 2:
		return score, 0.90, "code_arch"
	case hits == 1 || hasBigO:
		return score, 0.80, "reasoning"
	case n < 300:
		return score, 0.85, "simple"
	default:
		// Long ambiguous prose with no clear structural or domain cue.
		return score, 0.50, "ambiguous"
	}
}
