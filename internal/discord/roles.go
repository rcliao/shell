package discord

import "strings"

// ownerOnly are the commands a member may not run: the ones that change the
// conversation or the machine for everyone in it. /new throws away a session
// other people are using; the rest start and stop processes, open the
// machine to the internet, or change what the agent is.
//
// Everything else is open to any linked person, and so are steering,
// stopping, answering a question and regenerating a reply.
var ownerOnly = map[string]bool{
	"new":         true,
	"pm":          true,
	"tunnel":      true,
	"agent":       true,
	"personality": true,
	"skills":      true,
	"heartbeat":   true,
	"reload":      true,
	"reset":       true,
}

// OwnerOnlyCommand reports whether a command (without its slash) needs the
// owner role.
func OwnerOnlyCommand(cmd string) bool { return ownerOnly[strings.ToLower(cmd)] }

// commandName is the command in a typed "/name args" message, without the
// slash or a "@bot" suffix.
func commandName(text string) string {
	name := strings.TrimPrefix(strings.TrimSpace(text), "/")
	if i := strings.IndexAny(name, " \n\t"); i >= 0 {
		name = name[:i]
	}
	if i := strings.IndexByte(name, '@'); i >= 0 {
		name = name[:i]
	}
	return strings.ToLower(name)
}

// mayRun reports whether a Discord user may run a command. A person who is
// not linked may run nothing; callers have already turned them away.
func (h *Handler) mayRun(discordUserID, cmd string) bool {
	if !OwnerOnlyCommand(cmd) {
		return true
	}
	p, ok := h.addr.Person(discordUserID)
	return ok && p.Owner()
}

func ownerOnlyNotice(cmd string) string {
	return "Only an owner can use /" + cmd + "."
}
