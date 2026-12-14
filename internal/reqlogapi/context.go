package reqlogapi

import (
	"regexp"
	"strings"
)

// Client context is text that Claude Code, Codex and other clients add to the
// person's message: instructions, environment details, reminders, hook output
// and skill bodies. It arrives as user text, and is recognized by how a block
// starts. A block with a start that isn't listed here shows as a prompt until
// it is added; TestContextMarkers holds a real example of each.
var contextPrefixes = []string{
	"# Environment",                        // Claude Code
	"# AGENTS.md instructions",             // Codex
	"## Memory",                            // Codex
	"SessionStart hook additional context", // Claude Code hooks
	"You are Codex",                        // Codex
	"Base directory for this skill:",       // Claude Code skill body
	"The user hasn't heard from you",       // Claude Code nudge
	"Tool loaded.",                         // Claude Code ToolSearch
	"The following deferred tools",         // Claude Code ToolSearch
	"The following tools are no longer",    // Claude Code ToolSearch
	"Caveat: The messages below",           // Claude Code local commands
}

// contextTagRE is a block that starts with an XML-like tag, such as
// <system-reminder>, <environment_context> or <permissions instructions>.
// Claude Code's slash commands start with <command-message> or <command-name>,
// and promptText reads them as the command the person typed.
var contextTagRE = regexp.MustCompile(`^<[A-Za-z][\w -]*>`)

func isContext(text string) bool {
	t := strings.TrimSpace(text)
	if m := contextTagRE.FindString(t); m != "" {
		return !strings.HasPrefix(m, "<command-")
	}
	for _, p := range contextPrefixes {
		if strings.HasPrefix(t, p) {
			return true
		}
	}
	return false
}

// Codex's approval reviewer gets the agent's transcript as user text, in an
// input that starts with reviewHeader. Only the planned action, the block after
// reviewActionLabel, is the request; the rest of that input is context.
const (
	reviewHeader      = "The following is the Codex agent history"
	reviewActionLabel = "Planned action JSON:"
)

// markContext turns user text that is client context into ItemContext.
func markContext(items []Item) []Item {
	review, action := false, false
	for i := range items {
		if items[i].Kind != ItemUserText {
			continue
		}
		text := strings.TrimSpace(items[i].Text)
		if strings.HasPrefix(text, reviewHeader) {
			review = true
		}
		if (review && !action) || isContext(text) {
			items[i].Kind = ItemContext
		}
		action = review && text == reviewActionLabel
	}
	return items
}

var (
	commandNameRE = regexp.MustCompile(`<command-name>([^<]*)</command-name>`)
	commandArgsRE = regexp.MustCompile(`(?s)<command-args>(.*?)</command-args>`)
)

// promptText is user text as the person typed it: a Claude Code slash command
// block becomes "/name args", and other text is trimmed.
func promptText(text string) string {
	t := strings.TrimSpace(text)
	if !strings.HasPrefix(t, "<command-") {
		return t
	}
	name := commandNameRE.FindStringSubmatch(t)
	if name == nil {
		return t
	}
	out := strings.TrimSpace(name[1])
	if args := commandArgsRE.FindStringSubmatch(t); args != nil && strings.TrimSpace(args[1]) != "" {
		out += " " + strings.TrimSpace(args[1])
	}
	return out
}

// workdirRE finds the working directory in a client's environment context:
// Codex's <cwd> and Claude Code's "Primary working directory:".
var workdirRE = regexp.MustCompile(`<cwd>([^<\n]+)</cwd>|Primary working directory: ([^\n]+)`)

func workdirOf(text string) *string {
	m := workdirRE.FindStringSubmatch(text)
	if m == nil {
		return nil
	}
	dir := strings.TrimSpace(m[1] + m[2])
	if dir == "" {
		return nil
	}
	return &dir
}
