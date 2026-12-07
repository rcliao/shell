package discord

import (
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// PeerInfo is one fellow agent as this agent's config knows it: the name the
// family uses, the other names it answers to, and its bot username (the key
// both daemons agree on).
type PeerInfo struct {
	Name        string
	BotUsername string
	Aliases     []string
}

// Peers is the directory of the agents' Discord bot accounts.
//
// Config knows a peer by name and bot username, not by its Discord user id,
// and the id is what Discord puts on a message, a mention and a reply. So
// each daemon writes its own id into a directory both agents share when its
// gateway connects (Announce), one file per agent, and reads the others'
// from there. Nothing is configured by hand, a third agent joins by starting,
// and one file per agent means two daemons starting together cannot lose
// each other's entry.
//
// A nil *Peers is valid and knows nobody.
type Peers struct {
	dir   string
	self  string // own bot username, lowercased
	peers []PeerInfo

	mu     sync.Mutex
	ids    map[string]string // bot username (lowercased) → discord user id
	loaded time.Time
	re     *regexp.Regexp    // "@alias" for every peer with a known id
	alias  map[string]string // lowercased alias → discord user id
}

// peersReload is how stale the cached directory may get. A peer that starts
// later is picked up within this long.
const peersReload = 30 * time.Second

// peerIDSuffix names a directory entry: <bot username>.id.
const peerIDSuffix = ".id"

// NewPeers opens the directory at dir for the agent whose bot username is
// selfBot. peers are the fellow agents from config; one whose name could not
// be read is still listed, by bot username alone, so that it counts as a
// peer that has not announced itself. nil when there is no directory or no
// own name.
func NewPeers(dir, selfBot string, peers []PeerInfo) *Peers {
	selfBot = strings.ToLower(strings.TrimSpace(selfBot))
	if dir == "" || selfBot == "" {
		return nil
	}
	var others []PeerInfo
	for _, p := range peers {
		if b := strings.ToLower(strings.TrimSpace(p.BotUsername)); b != "" && b != selfBot {
			p.BotUsername = b
			others = append(others, p)
		}
	}
	return &Peers{dir: dir, self: selfBot, peers: others}
}

// Announce records this agent's own Discord user id for its peers to read.
func (p *Peers) Announce(discordID string) {
	if p == nil || discordID == "" {
		return
	}
	if _, err := parseSnowflake(discordID); err != nil {
		slog.Warn("discord: own bot id not announced", "error", err)
		return
	}
	if err := os.MkdirAll(p.dir, 0o755); err != nil {
		slog.Warn("discord: peer directory", "error", err)
		return
	}
	path := filepath.Join(p.dir, p.self+peerIDSuffix)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(discordID+"\n"), 0o644); err != nil {
		slog.Warn("discord: announce bot id", "error", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		slog.Warn("discord: announce bot id", "error", err)
	}
}

// load refreshes the cache from the directory when it is stale. Callers hold mu.
func (p *Peers) load() {
	if p.ids != nil && time.Since(p.loaded) < peersReload {
		return
	}
	ids := map[string]string{}
	entries, _ := os.ReadDir(p.dir)
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, peerIDSuffix) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(p.dir, name))
		if err != nil {
			continue
		}
		id := strings.TrimSpace(string(data))
		if _, err := parseSnowflake(id); err != nil {
			continue
		}
		ids[strings.ToLower(strings.TrimSuffix(name, peerIDSuffix))] = id
	}
	p.ids, p.loaded = ids, time.Now()

	p.alias = map[string]string{}
	var names []string
	for _, peer := range p.peers {
		id := ids[peer.BotUsername]
		if id == "" {
			continue
		}
		for _, raw := range append([]string{peer.Name, peer.BotUsername}, peer.Aliases...) {
			a := strings.ToLower(strings.TrimSpace(raw))
			if a == "" {
				continue
			}
			if _, dup := p.alias[a]; !dup {
				p.alias[a] = id
				names = append(names, regexp.QuoteMeta(a))
			}
		}
	}
	p.re = nil
	if len(names) > 0 {
		// Longest first, as in Mentions. No trailing \b: an alias may end in a
		// CJK character, which Go's \b does not treat as a word character, so
		// the end is checked by hand in Render.
		sort.Slice(names, func(i, j int) bool { return len(names[i]) > len(names[j]) })
		p.re = regexp.MustCompile(`(?i)(^|[^\w@/])@(` + strings.Join(names, "|") + `)`)
	}
}

// ID returns the Discord user id of the peer with this bot username.
func (p *Peers) ID(botUsername string) (string, bool) {
	if p == nil {
		return "", false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load()
	b := strings.ToLower(strings.TrimSpace(botUsername))
	if b == p.self {
		return "", false
	}
	id, ok := p.ids[b]
	return id, ok
}

// Name returns the family's name for the peer that owns a Discord user id.
// ok is false for anyone else, including a bot that is not an agent.
func (p *Peers) Name(discordID string) (string, bool) {
	if p == nil || discordID == "" {
		return "", false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load()
	for _, peer := range p.peers {
		if p.ids[peer.BotUsername] == discordID {
			if peer.Name != "" {
				return peer.Name, true
			}
			return peer.BotUsername, true
		}
	}
	return "", false
}

// YieldsTo reports whether a mention of this bot account means "this message
// is for a fellow agent, stay out". A known peer does. A bot that is not an
// agent (a music or utility bot) does not. Until every configured peer has
// announced itself the directory cannot tell the two apart, so any bot counts,
// which is what the handler did before the directory existed.
func (p *Peers) YieldsTo(discordID string) bool {
	if p == nil {
		return true
	}
	if _, ok := p.Name(discordID); ok {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load()
	for _, peer := range p.peers {
		if p.ids[peer.BotUsername] == "" {
			return true
		}
	}
	return false
}

// Names lists the peers' names, sorted, for the prompt. These come from
// config, not the directory, so the prompt does not change as peers start.
func (p *Peers) Names() []string {
	if p == nil {
		return nil
	}
	var out []string
	for _, peer := range p.peers {
		if n := strings.TrimSpace(peer.Name); n != "" {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// Render replaces "@peer" with the peer's Discord mention, so a hand-off is
// visible as one. It adds nobody to the message's allowed pings: the peer is
// told through the task store, and a bot has no phone to buzz. Code blocks
// and inline code are left alone.
func (p *Peers) Render(text string) string {
	if p == nil || !strings.Contains(text, "@") {
		return text
	}
	p.mu.Lock()
	p.load()
	re, alias := p.re, p.alias
	p.mu.Unlock()
	if re == nil {
		return text
	}
	var out strings.Builder
	for i, part := range splitCode(text) {
		if i%2 == 1 {
			out.WriteString(part)
			continue
		}
		last := 0
		for _, m := range re.FindAllStringSubmatchIndex(part, -1) {
			// m[4]:m[5] is the alias; the name must end there.
			if continuesWord(m[5], part) {
				continue
			}
			out.WriteString(part[last:m[3]]) // up to and including the lead character
			out.WriteString("<@" + alias[strings.ToLower(part[m[4]:m[5]])] + ">")
			last = m[5]
		}
		out.WriteString(part[last:])
	}
	return out.String()
}

// continuesWord reports whether the text after an ASCII alias carries on as
// the same word ("@pikachu" is not "@pika"). An alias that ends in a
// non-ASCII character has no such boundary to check.
func continuesWord(end int, s string) bool {
	if end >= len(s) || s[end-1] >= 0x80 {
		return false
	}
	c := s[end]
	return c == '_' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}
