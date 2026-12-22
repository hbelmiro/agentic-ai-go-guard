// Package guard decides whether a shell command is a safe go command that
// can be auto-allowed by a Claude Code or Codex hook.
//
// The guard uses a positive-list approach and fails closed: any command,
// flag, or redirect that is not explicitly recognized returns Ask, which
// defers to the host's normal permission flow.
package guard

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

const (
	Allow = "allow"
	Ask   = "ask"
)

var allowedSubcommands = map[string]bool{
	"test":    true,
	"vet":     true,
	"build":   true,
	"list":    true,
	"version": true,
	"env":     true,
}

// Flags that execute or load external code, or redirect where the go
// toolchain writes. Matched as exact tokens or as -flag=value prefixes.
var deniedGoFlags = []string{
	"-exec",
	"-toolexec",
	"-vettool",
	"-overlay",
	"-modfile",
	"-pkgdir",
}

// go env flags that persist toolchain config globally.
var deniedEnvSubcommandFlags = map[string]bool{
	"-w": true,
	"-u": true,
}

// Env-var prefixes that must not be overridden: binary or loader resolution
// (PATH, LD_*, DYLD_*, CC, CXX), or toolchain behavior that executes code
// and files (GOFLAGS, GOTOOLCHAIN) or redirects writes (GOCACHE, GOMODCACHE,
// GOPATH), or shell startup files (SHELL, BASH_ENV, ENV).
var deniedEnvNames = []string{
	"PATH",
	"SHELL",
	"BASH_ENV",
	"ENV",
	"CC",
	"CXX",
	"GOFLAGS",
	"GOTOOLCHAIN",
	"GOCACHE",
	"GOMODCACHE",
	"GOPATH",
	"GOROOT",
	"GOENV",
	"GOEXPERIMENT",
}

var deniedEnvPrefixes = []string{
	"LD_",
	"DYLD_",
	"CGO_", // CGO_ENABLED is allowed via allowedEnvNames below
	"GIT_", // the go tool runs git for VCS stamping; config can reach hooks
	"GCONV_PATH",
}

var allowedEnvPrefixExceptions = map[string]bool{
	"CGO_ENABLED": true,
}

// Filters may only consume stdin. Each rule allows a small flag set and at
// most one positional argument (a grep pattern); anything else asks.
type filterRule struct {
	booleanFlags  map[string]bool
	valueFlags    map[string]bool
	numericFlag   bool
	maxPositional int
}

var filterRules = map[string]filterRule{
	"tail": {
		booleanFlags:  map[string]bool{},
		valueFlags:    map[string]bool{"-n": true, "--lines": true},
		numericFlag:   true,
		maxPositional: 0,
	},
	"head": {
		booleanFlags:  map[string]bool{},
		valueFlags:    map[string]bool{"-n": true, "--lines": true},
		numericFlag:   true,
		maxPositional: 0,
	},
	"wc": {
		booleanFlags:  map[string]bool{"-l": true, "-w": true, "-c": true},
		valueFlags:    map[string]bool{},
		maxPositional: 0,
	},
	"cat": {
		booleanFlags:  map[string]bool{},
		valueFlags:    map[string]bool{},
		maxPositional: 0,
	},
	"sort": {
		booleanFlags:  map[string]bool{"-r": true, "-n": true, "-u": true},
		valueFlags:    map[string]bool{},
		maxPositional: 0,
	},
	"uniq": {
		booleanFlags:  map[string]bool{"-c": true, "-d": true},
		valueFlags:    map[string]bool{},
		maxPositional: 0,
	},
	"grep": {
		booleanFlags:  map[string]bool{"-i": true, "-v": true, "-c": true, "-n": true, "-E": true},
		valueFlags:    map[string]bool{"-e": true, "--regexp": true},
		maxPositional: 1,
	},
}

var allowedRedirects = map[string]bool{
	"2>&1":        true,
	">/dev/null":  true,
	"2>/dev/null": true,
}

var errUnterminatedQuote = errors.New("unterminated quote")

// splitCompound splits a command on &&, ||, ;, and | separators, ignoring
// separators inside single quotes, double quotes, or after a backslash. It
// returns the parts (with their original spacing) and the separator that
// preceded each part after the first.
func splitCompound(command string) ([]string, []string) {
	var parts []string
	var seps []string
	var current strings.Builder
	inSingle := false
	inDouble := false

	runes := []rune(command)
	for i := 0; i < len(runes); i++ {
		c := runes[i]

		switch {
		case c == '\'' && !inDouble:
			inSingle = !inSingle
			current.WriteRune(c)
		case c == '"' && !inSingle:
			inDouble = !inDouble
			current.WriteRune(c)
		case c == '\\' && !inSingle && i+1 < len(runes):
			current.WriteRune(c)
			i++
			current.WriteRune(runes[i])
		case !inSingle && !inDouble:
			switch {
			case c == '&' && i+1 < len(runes) && runes[i+1] == '&':
				parts = append(parts, current.String())
				seps = append(seps, "&&")
				current.Reset()
				i++
			case c == '|' && i+1 < len(runes) && runes[i+1] == '|':
				parts = append(parts, current.String())
				seps = append(seps, "||")
				current.Reset()
				i++
			case c == ';' || c == '|':
				parts = append(parts, current.String())
				seps = append(seps, string(c))
				current.Reset()
			default:
				current.WriteRune(c)
			}
		default:
			current.WriteRune(c)
		}
	}

	parts = append(parts, current.String())
	return parts, seps
}

// hasUnmodeledSyntax reports shell syntax the splitter does not model and
// therefore cannot evaluate: newlines, subshell or process-substitution
// parentheses, braces, and a single & (background) that is not part of &&
// or a >&n redirect. All are outside quotes only.
func hasUnmodeledSyntax(command string) bool {
	if strings.ContainsAny(command, "\n\r") {
		return true
	}

	runes := []rune(command)
	inSingle := false
	inDouble := false
	lastUnquoted := ' '

	for i := 0; i < len(runes); i++ {
		c := runes[i]
		switch {
		case c == '\\' && !inSingle && i+1 < len(runes):
			// Consume the escaped rune, matching splitCompound: otherwise
			// an escaped quote would flip the quote state here while the
			// splitter keeps it closed, hiding separators as "quoted".
			i++
		case c == '\'' && !inDouble:
			inSingle = !inSingle
		case c == '"' && !inSingle:
			inDouble = !inDouble
		case !inSingle && !inDouble:
			if c == '(' || c == ')' || c == '{' || c == '}' {
				return true
			}
			if c == '&' {
				next := ' '
				if i+1 < len(runes) {
					next = runes[i+1]
				}
				if next != '&' && lastUnquoted != '&' && lastUnquoted != '>' {
					return true
				}
			}
			if !unicode.IsSpace(c) {
				lastUnquoted = c
			}
		}
	}
	return inSingle || inDouble
}

// tokenize splits a shell-like string into words, honoring single quotes,
// double quotes, and backslash escapes. Inside double quotes a backslash
// only escapes ", \, $, and backtick, matching shell semantics.
func tokenize(s string) ([]string, error) {
	var tokens []string
	var current []rune
	hasToken := false

	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		c := runes[i]

		switch {
		case c == '\'':
			hasToken = true
			i++
			for i < len(runes) && runes[i] != '\'' {
				current = append(current, runes[i])
				i++
			}
			if i >= len(runes) {
				return nil, errUnterminatedQuote
			}
		case c == '"':
			hasToken = true
			i++
			for i < len(runes) && runes[i] != '"' {
				if runes[i] == '\\' && i+1 < len(runes) {
					next := runes[i+1]
					if next == '"' || next == '\\' || next == '$' || next == '`' {
						i++
					}
				}
				current = append(current, runes[i])
				i++
			}
			if i >= len(runes) {
				return nil, errUnterminatedQuote
			}
		case c == '\\':
			if i+1 >= len(runes) {
				return nil, errUnterminatedQuote
			}
			hasToken = true
			current = append(current, runes[i+1])
			i++
		case unicode.IsSpace(c):
			if hasToken {
				tokens = append(tokens, string(current))
				current = nil
				hasToken = false
			}
		default:
			hasToken = true
			current = append(current, c)
		}
	}

	if hasToken {
		tokens = append(tokens, string(current))
	}

	return tokens, nil
}

// normalizeGoFlag maps the --flag form onto -flag: Go's flag package accepts
// both, so denylists must too.
func normalizeGoFlag(tok string) string {
	if strings.HasPrefix(tok, "--") {
		return tok[1:]
	}
	return tok
}

func isDeniedEnvAssignment(word string) bool {
	name, _, ok := strings.Cut(word, "=")
	if !ok {
		return false
	}
	if slices.Contains(deniedEnvNames, name) {
		return true
	}
	if allowedEnvPrefixExceptions[name] {
		return false
	}
	for _, prefix := range deniedEnvPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func isEnvAssignment(word string) bool {
	if strings.HasPrefix(word, "-") || word == "go" {
		return false
	}
	return strings.Contains(word, "=") && !strings.HasPrefix(word, "=")
}

func stripEnvPrefix(tokens []string) ([]string, bool) {
	i := 0
	for i < len(tokens) && isEnvAssignment(tokens[i]) {
		if isDeniedEnvAssignment(tokens[i]) {
			return nil, false
		}
		i++
	}
	return tokens[i:], true
}

// redirectsAreSafe rejects any token containing > or < unless it is exactly
// one of the whitelisted forms. This also catches fd-prefixed (1>out),
// append (>>), both-streams (>&), and <> forms.
func redirectsAreSafe(tokens []string) bool {
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if allowedRedirects[tok] {
			continue
		}
		if tok == ">" && i+1 < len(tokens) && tokens[i+1] == "/dev/null" {
			i++
			continue
		}
		if strings.ContainsAny(tok, "><") {
			return false
		}
	}
	return true
}

func hasDeniedGoFlag(tokens []string) bool {
	for _, tok := range tokens {
		flag := normalizeGoFlag(tok)
		for _, denied := range deniedGoFlags {
			if flag == denied || strings.HasPrefix(flag, denied+"=") {
				return true
			}
		}
	}
	return false
}

// hasUnsafeOutputTarget reports an -o flag whose target escapes the working
// tree: absolute paths, ~, or parent traversal.
func hasUnsafeOutputTarget(tokens []string) bool {
	for i := 0; i < len(tokens); i++ {
		flag := normalizeGoFlag(tokens[i])
		target := ""
		if flag == "-o" && i+1 < len(tokens) {
			target = tokens[i+1]
			i++
		} else if t, ok := strings.CutPrefix(flag, "-o="); ok {
			target = t
		} else if strings.HasPrefix(flag, "-o") && flag != "-o" {
			target = flag[2:]
		}
		if target != "" &&
			(strings.HasPrefix(target, "/") || strings.HasPrefix(target, "~") || strings.HasPrefix(target, "..")) {
			return true
		}
	}
	return false
}

func isAllowedGoCommand(tokens []string) bool {
	if len(tokens) < 2 || tokens[0] != "go" || !allowedSubcommands[tokens[1]] {
		return false
	}
	if hasDeniedGoFlag(tokens[2:]) || hasUnsafeOutputTarget(tokens[2:]) {
		return false
	}
	if tokens[1] == "env" {
		for _, tok := range tokens[2:] {
			if deniedEnvSubcommandFlags[normalizeGoFlag(tok)] {
				return false
			}
		}
	}
	return true
}

func isAllowedFilter(tokens []string) bool {
	rule, ok := filterRules[tokens[0]]
	if !ok {
		return false
	}
	positional := 0
	for i := 1; i < len(tokens); i++ {
		tok := tokens[i]
		switch {
		case rule.valueFlags[tok]:
			i++
		case strings.HasPrefix(tok, "--lines=") || strings.HasPrefix(tok, "--regexp="):
			// attached value form
		case rule.numericFlag && strings.HasPrefix(tok, "-") && isNumericFlag(tok[1:]):
			// tail -8 / head -20
		case rule.booleanFlags[tok]:
		case strings.HasPrefix(tok, "-"):
			return false
		default:
			positional++
			if positional > rule.maxPositional {
				return false
			}
		}
	}
	return true
}

func isNumericFlag(s string) bool {
	if s == "" {
		return false
	}
	_, err := strconv.Atoi(strings.TrimPrefix(s, "+"))
	return err == nil
}

func evaluateSingle(part string, inPipelineTail bool) string {
	tokens, err := tokenize(part)
	if err != nil || len(tokens) == 0 {
		return Ask
	}

	if !redirectsAreSafe(tokens) {
		return Ask
	}

	tokens, envOk := stripEnvPrefix(tokens)
	if !envOk || len(tokens) == 0 {
		return Ask
	}

	if isAllowedGoCommand(tokens) {
		return Allow
	}

	if inPipelineTail && isAllowedFilter(tokens) {
		return Allow
	}

	return Ask
}

// EvaluateCommand returns Allow when every part of the command is a
// recognized safe go command (or a read-only filter in a pipeline tail);
// otherwise it returns Ask.
func EvaluateCommand(command string) string {
	if strings.Contains(command, "$(") || strings.Contains(command, "`") {
		return Ask
	}
	if hasUnmodeledSyntax(command) {
		return Ask
	}

	parts, seps := splitCompound(command)
	if len(parts) == 1 && strings.TrimSpace(parts[0]) == "" {
		return Ask
	}

	for i, part := range parts {
		stripped := strings.TrimSpace(part)
		if stripped == "" {
			// An empty part means a dangling or leading separator
			// ("go test &&", "| tail -8"): fail closed.
			if len(parts) > 1 {
				return Ask
			}
			continue
		}
		inPipelineTail := i > 0 && seps[i-1] == "|"
		if evaluateSingle(stripped, inPipelineTail) == Ask {
			return Ask
		}
	}

	return Allow
}

// ContainsGoCommand reports whether any part of the command starts a go
// invocation (after env-var assignments). The hook uses it to stay silent on
// commands that do not involve go at all.
func ContainsGoCommand(command string) bool {
	if hasUnmodeledSyntax(command) {
		return false
	}
	parts, _ := splitCompound(command)
	for _, part := range parts {
		tokens, err := tokenize(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		tokens, _ = stripEnvPrefix(tokens)
		if len(tokens) > 0 && tokens[0] == "go" {
			return true
		}
	}
	return false
}
