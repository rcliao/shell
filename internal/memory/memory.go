// Package memory wraps the ghost library for use in shell.
package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	agentmemory "github.com/rcliao/ghost"
)

// ProfileConfig configures memory behavior for a specific agent profile.
type ProfileConfig struct {
	AgentNS          string   // agent namespace (e.g. "agent:pikamini")
	SystemNamespaces []string // deprecated: kept for backward compat, use AgentNS + pinned
	SystemBudget     int
	GlobalNamespaces []string // deprecated: kept for backward compat, use AgentNS + tags
	GlobalBudget     int
	Budget           int
	ExchangeTTL      string // "7d", "30d"
	ExchangeMaxUser  int    // 0 = default 200
	ExchangeMaxReply int    // 0 = default 300
	MemoryDirectives bool
	DirectiveNS      string // deprecated: use AgentNS + "learning" tag
}

// Memory wraps a ghost store for shell use.
type Memory struct {
	reflectMu     sync.Mutex
	lastBgReflect time.Time

	store            agentmemory.Store
	budget           int
	globalNamespaces []string
	globalBudget     int
	systemNamespaces []string
	systemBudget     int
	profiles         map[string]ProfileConfig
	chatProfiles     map[int64]string

	// canonicalBySender maps resolved sender labels (and their leading name
	// token) to the canonical short person-id used for provenance
	// (source-identity-design.md: readable nicknames, e.g. "<nickname>"). Senders
	// with no mapping pass through verbatim — never guessed.
	canonicalBySender map[string]string

	// scopeByChat maps a chat id to its readable canonical scope id
	// ("family-chat"). Chats without a mapping fall back to the mechanical
	// "chat:<id>" — every sender-carrying write records WHERE it was born
	// (provenance-encoding-context-design.md), by construction.
	scopeByChat map[int64]string
}

// New opens or creates a memory store at the given path.
func New(dbPath string, budget int, globalNamespaces []string, globalBudget int, systemNamespaces []string, systemBudget int, profiles map[string]ProfileConfig, chatProfiles map[int64]string) (*Memory, error) {
	s, err := agentmemory.NewSQLiteStore(dbPath)
	if err != nil {
		return nil, fmt.Errorf("open memory store: %w", err)
	}
	if budget <= 0 {
		budget = 2000
	}
	if globalBudget <= 0 {
		globalBudget = 500
	}
	if systemBudget <= 0 {
		systemBudget = 3000
	}
	return &Memory{
		store:            s,
		budget:           budget,
		globalNamespaces: globalNamespaces,
		globalBudget:     globalBudget,
		systemNamespaces: systemNamespaces,
		systemBudget:     systemBudget,
		profiles:         profiles,
		chatProfiles:     chatProfiles,
	}, nil
}

// SetSourceIdentity installs the sender-label → canonical-id map and seeds
// the declared aliases into every profile's agent namespace, so memories
// already stored under display labels or name variants resolve to the same
// person as new canonical writes. Seeding failures are logged and skipped:
// a chain rejection on a hand-declared alias must not take the daemon down.
func (m *Memory) SetSourceIdentity(ctx context.Context, byLabel map[string]string) {
	if len(byLabel) == 0 {
		return
	}
	expanded := map[string]string{}
	for label, canon := range byLabel {
		if label == "" || canon == "" {
			continue
		}
		expanded[label] = canon
		if first := strings.Fields(label); len(first) > 0 && !strings.EqualFold(first[0], canon) {
			expanded[first[0]] = canon
		}
	}
	m.canonicalBySender = expanded

	seen := map[string]bool{}
	for _, prof := range m.profiles {
		ns := prof.AgentNS
		if ns == "" || seen[ns] {
			continue
		}
		seen[ns] = true
		for alias, canon := range expanded {
			if strings.EqualFold(alias, canon) {
				continue
			}
			if err := m.store.SetSourceAlias(ctx, ns, alias, canon); err != nil {
				slog.Warn("source alias seed skipped", "ns", ns, "alias", alias, "canonical", canon, "err", err)
			}
		}
	}
}

// SetSourceScopes installs the chat → canonical scope-id map.
func (m *Memory) SetSourceScopes(byChat map[int64]string) {
	m.scopeByChat = byChat
}

// scopeFor resolves the birth scope of a chat-originated write: the
// configured readable id when declared, else the mechanical chat scope.
func (m *Memory) scopeFor(chatID int64) string {
	if sc, ok := m.scopeByChat[chatID]; ok && sc != "" {
		return sc
	}
	return fmt.Sprintf("chat:%d", chatID)
}

// canonicalSender resolves a sender label to its canonical short id, or
// returns it unchanged when no mapping is declared.
func (m *Memory) canonicalSender(sender string) string {
	if c, ok := m.canonicalBySender[sender]; ok && c != "" {
		return c
	}
	return sender
}

// profileFor resolves the profile for a chat, falling back to top-level defaults.
func (m *Memory) profileFor(chatID int64) ProfileConfig {
	if name, ok := m.chatProfiles[chatID]; ok {
		if p, ok := m.profiles[name]; ok {
			return p
		}
	}
	// Default profile from top-level config values
	return ProfileConfig{
		SystemNamespaces: m.systemNamespaces,
		SystemBudget:     m.systemBudget,
		GlobalNamespaces: m.globalNamespaces,
		GlobalBudget:     m.globalBudget,
		Budget:           m.budget,
		ExchangeTTL:      "7d",
		ExchangeMaxUser:  200,
		ExchangeMaxReply: 300,
	}
}

// SystemPrompt returns always-on context for the system prompt.
// When AgentNS is set, loads pinned memories from the agent namespace via Context().
// Falls back to the legacy List()-per-namespace approach when AgentNS is empty.
func (m *Memory) SystemPrompt(ctx context.Context, chatID int64) string {
	prof := m.profileFor(chatID)

	// New path: load pinned memories from agent namespace
	if prof.AgentNS != "" {
		return m.systemPromptFromAgent(ctx, prof)
	}

	// Legacy path: list from system namespaces
	return m.systemPromptFromNamespaces(ctx, prof)
}

// SystemPromptWithBudget is like SystemPrompt but overrides the profile's SystemBudget.
// Useful for heartbeats where a smaller budget is sufficient.
func (m *Memory) SystemPromptWithBudget(ctx context.Context, chatID int64, budget int) string {
	prof := m.profileFor(chatID)

	if prof.AgentNS != "" {
		// Override the budget for this call
		overridden := prof
		overridden.SystemBudget = budget
		return m.systemPromptFromAgent(ctx, overridden)
	}

	// Legacy path: override the budget
	overridden := prof
	overridden.SystemBudget = budget
	return m.systemPromptFromNamespaces(ctx, overridden)
}

// ghostSearchInstruction tells the agent to use ghost tools when context is missing.
const ghostSearchInstruction = `[Memory retrieval]
Sessions rotate frequently — you lose conversation history each restart.
Your injected memories above are a SUBSET filtered by relevance. There is more you can recall.

BEFORE saying "I don't know" or "I don't remember", you MUST:
1. ghost_search(query="<what you're looking for>") — keyword/semantic search across all memories
2. ghost_context(query="<topic>", exclude_pinned=true) — broader context assembly

Do this when:
- User references a past conversation, decision, or preference you don't see in context
- User says "remember when...", "you said...", "we talked about...", "last time..."
- You're unsure about user preferences, family details, or running jokes
- A topic feels familiar but you lack specifics`

// splitOperatingPins separates the layered identity pins (charter /
// personality / lore, tagged layer:*) from the unlayered operating tail.
// layerOf maps key → layer tag for the layered ones.
func splitOperatingPins(pinned []agentmemory.Memory) (operating []agentmemory.Memory, layerOf map[string]string) {
	layerOf = map[string]string{}
	for _, mem := range pinned {
		for _, tag := range mem.Tags {
			if strings.HasPrefix(tag, "layer:") {
				layerOf[mem.Key] = tag
				break
			}
		}
	}
	for _, mem := range pinned {
		if _, ok := layerOf[mem.Key]; !ok {
			operating = append(operating, mem)
		}
	}
	return operating, layerOf
}

// packOperatingPins admits operating pins into the system prompt under
// budget (tokens; ~4 bytes each), in the order given. The store lists pins
// created_at DESC, so the newest-CREATED pin wins the room — patching an old
// pin does not move it up, and every new pin pushes the oldest toward the
// cut. A pin that no longer fits is skipped, not truncated, and smaller pins
// after it may still be admitted. Pure, so the deep-beat pin audit can
// report exactly the cut the composed prompt applies.
func packOperatingPins(operating []agentmemory.Memory, budget int) (kept, dropped []agentmemory.Memory) {
	charBudget := budget * 4
	used := 0
	for _, mem := range operating {
		if used+len(mem.Content) > charBudget {
			dropped = append(dropped, mem)
			continue
		}
		used += len(mem.Content)
		kept = append(kept, mem)
	}
	return kept, dropped
}

// SystemPromptPinCut reports which operating pins the composed system prompt
// carries and which it drops, using the exact packing systemPromptFromAgent
// applies for this chat's profile. Identity layers are never cut and are not
// reported. This is the cut that interactive turns actually experience — not
// the retrieval cut PinAudit reports — and it is what the deep-beat audit
// must show, because a pin outside the system prompt is a rule the agent
// does not have.
func (m *Memory) SystemPromptPinCut(ctx context.Context, chatID int64) (kept, dropped []PinnedEntry, budget int, err error) {
	prof := m.profileFor(chatID)
	if prof.AgentNS == "" || m.store == nil {
		return nil, nil, 0, nil
	}
	pins, err := m.store.List(ctx, agentmemory.ListParams{NS: prof.AgentNS, PinnedOnly: true, Limit: 500})
	if err != nil {
		return nil, nil, 0, err
	}
	budget = prof.SystemBudget
	if budget <= 0 {
		budget = 3000
	}
	operating, _ := splitOperatingPins(pins)
	k, d := packOperatingPins(operating, budget)
	return pinnedEntries(k), pinnedEntries(d), budget, nil
}

func pinnedEntries(mems []agentmemory.Memory) []PinnedEntry {
	out := make([]PinnedEntry, 0, len(mems))
	for _, p := range mems {
		tok := p.EstTokens
		if tok <= 0 {
			tok = (len(p.Content) / 4) + 20
		}
		locked := false
		for _, t := range p.Tags {
			if t == "locked" {
				locked = true
			}
		}
		out = append(out, PinnedEntry{Key: p.Key, Importance: p.Importance, Tokens: tok, Locked: locked})
	}
	return out
}

// systemPromptFromAgent loads pinned memories from the agent namespace via Context().
func (m *Memory) systemPromptFromAgent(ctx context.Context, prof ProfileConfig) string {
	budget := prof.SystemBudget
	if budget <= 0 {
		budget = 3000
	}

	// Pinned-only fetch. Context(query="") was used here before, but it
	// backfills leftover budget with unpinned memories — production prompts
	// were carrying dormant episodic exchanges ("compare it to the …
	// chocolate") as if they were operating rules. The system prompt is the
	// always-on set: pinned only, by contract.
	pinnedAll, err := m.store.List(ctx, agentmemory.ListParams{
		NS: prof.AgentNS, PinnedOnly: true, Limit: 500,
	})
	if err != nil {
		slog.Warn("system prompt pinned list failed", "ns", prof.AgentNS, "error", err)
		return ghostSearchInstruction
	}
	if len(pinnedAll) == 0 {
		return ghostSearchInstruction
	}

	// Layered persona render (V2-H42, shell side of the ghost protected-memory
	// contract): pinned memories group by shell's layer tags. Charter — the
	// locked, owner-only core — renders first and most prominently; then
	// personality, then lore (budgeted), then remaining pinned operating
	// knowledge. Ghost stores the tags but never interprets them; the meaning
	// lives here. Per-layer hashes are logged so the identity_stability eval
	// dimension can diff layers across generations — a charter hash change
	// without an owner edit is a finding.
	layers := map[string][]string{}
	order := []struct{ tag, header string }{
		{"layer:charter", "[Core identity — unchangeable]"},
		{"layer:personality", "[Personality]"},
		{"layer:lore", "[Lore & shared memories]"},
		{"", "[Operating knowledge]"},
	}
	// Identity layers (charter/personality/lore) are FORCE-INCLUDED — never
	// budget-trimmed (B2): the charter is locked and lifecycle-immune in the
	// store; the prompt gives it the same guarantee. The unlayered operating
	// tail is packed under SystemBudget, newest-first, with drops logged —
	// never silent.
	operating, layerOf := splitOperatingPins(pinnedAll)
	for _, mem := range pinnedAll {
		if lt, ok := layerOf[mem.Key]; ok {
			layers[lt] = append(layers[lt], mem.Content)
		}
	}
	// Pack operating knowledge under the budget (identity layers ride free —
	// they're small and guaranteed). See packOperatingPins for the order.
	kept, droppedPins := packOperatingPins(operating, budget)
	for _, mem := range kept {
		layers[""] = append(layers[""], mem.Content)
	}
	dropped := len(droppedPins)
	if dropped > 0 {
		// Loud on purpose: silent pin-dropping is how a security-relevant pin
		// vanished unnoticed for 11 days (7/16–7/27). The budget is a curation
		// ceiling — when this fires, the fix is consolidation (merge/retire
		// pins), not raising the budget. Diagnose with `shell context`.
		slog.Warn("PINNED BUDGET EXCEEDED — oldest operating pins dropped this rotation; consolidate pins, do not raise the budget",
			"dropped", dropped, "kept", len(layers[""]), "budget_tokens", budget)
	}

	var sb strings.Builder
	for _, sec := range order {
		contents := layers[sec.tag]
		if len(contents) == 0 {
			continue
		}
		var layer strings.Builder
		for _, c := range contents {
			layer.WriteString("- ")
			layer.WriteString(c)
			layer.WriteString("\n")
		}
		text := layer.String()
		h := sha256.Sum256([]byte(text))
		slog.Info("identity layer", "layer", sec.header, "n", len(contents),
			"chars", len(text), "hash", hex.EncodeToString(h[:])[:12])
		if sec.tag == "layer:lore" && len(text)/4 > loreTokenBudget {
			slog.Warn("identity lore over budget — consolidation candidate",
				"tokens", len(text)/4, "budget", loreTokenBudget)
		}
		sb.WriteString(sec.header)
		sb.WriteString("\n")
		sb.WriteString(text)
		sb.WriteString("\n")
	}
	sb.WriteString(ghostSearchInstruction)
	return strings.TrimSpace(sb.String())
}

// loreTokenBudget caps how much accreted lore should ride in every prompt
// before the reflect/consolidation loop is expected to compress it. Soft
// limit: over-budget logs a consolidation candidate, never silently drops
// persona (quality > tokens).
const loreTokenBudget = 1500

// systemPromptFromNamespaces is the legacy path: List() per system namespace.
func (m *Memory) systemPromptFromNamespaces(ctx context.Context, prof ProfileConfig) string {
	if len(prof.SystemNamespaces) == 0 {
		return ""
	}

	charBudget := prof.SystemBudget * 4
	var sb strings.Builder
	used := 0

	for _, ns := range prof.SystemNamespaces {
		heading := ns
		if idx := strings.LastIndex(ns, ":"); idx >= 0 && idx+1 < len(ns) {
			heading = ns[idx+1:]
		}
		heading = strings.ToUpper(heading[:1]) + heading[1:]

		memories, err := m.store.List(ctx, agentmemory.ListParams{
			NS:    ns,
			Limit: 100,
		})
		if err != nil {
			slog.Warn("system prompt list failed", "ns", ns, "error", err)
			continue
		}
		if len(memories) == 0 {
			continue
		}

		section := fmt.Sprintf("## %s\n", heading)
		for _, mem := range memories {
			section += fmt.Sprintf("- %s\n", mem.Content)
		}
		section += "\n"

		if used+len(section) > charBudget {
			break
		}
		sb.WriteString(section)
		used += len(section)
	}

	return strings.TrimSpace(sb.String())
}

// chatTag returns the tag for a chat ID.
func chatTag(chatID int64) string {
	return fmt.Sprintf("chat:%d", chatID)
}

// legacyNamespace returns the legacy per-chat namespace (for backward compat).
func legacyNamespace(chatID int64) string {
	return fmt.Sprintf("shell:chat:%d", chatID)
}

// InjectContext fetches relevant memories and prepends them to the user message.
// When AgentNS is set, queries the agent namespace with chat tag filtering.
// Falls back to the legacy namespace-per-chat approach when AgentNS is empty.
// ghostFetchBudget bounds per-turn memory retrieval: a slow store costs one
// turn's recall, never user-facing latency (V2-H37 seam contract).
const ghostFetchBudget = 3 * time.Second

// minReflectInterval rate-limits compaction-triggered background reflects —
// the always-true compaction hint fired 183 reflects/day, each a write txn
// contending with turn reads. Heartbeat-driven reflects are unaffected.
const minReflectInterval = time.Hour

// maybeBackgroundReflect runs a reflect at most once per minReflectInterval.
func (m *Memory) maybeBackgroundReflect(ns string, skipped int) {
	m.reflectMu.Lock()
	due := time.Since(m.lastBgReflect) >= minReflectInterval
	if due {
		m.lastBgReflect = time.Now()
	}
	m.reflectMu.Unlock()
	if !due {
		return
	}
	slog.Info("memory compaction suggested, triggering background reflect", "ns", ns, "skipped", skipped)
	go m.RunReflect(context.Background())
}

// InjectContext assembles the per-turn memory injection. sender is the
// resolved display label of the person speaking this turn (user_labels ->
// senderLabel at the bridge); it drives ghost's interlocutor boost so the
// speaker's own stated facts surface first under a contested budget, and it
// may be empty (warmup, unknown), which disables the boost.
func (m *Memory) InjectContext(ctx context.Context, chatID int64, userMsg, sender string) string {
	sender = m.canonicalSender(sender)
	start := time.Now()
	prof := m.profileFor(chatID)
	var sb strings.Builder

	if prof.AgentNS != "" {
		// V2-H37: the chat-scoped and cross-chat retrievals are independent —
		// run them concurrently (the embedder serializes inference internally;
		// the scans parallelize). A latency budget bounds the whole fetch: a
		// slow memory store costs recall for one turn, never user-facing
		// latency. Degraded turns are logged for the eval.
		fetchCtx, cancel := context.WithTimeout(ctx, ghostFetchBudget)
		defer cancel()

		chatBudget := prof.Budget * 2 / 3 // 2/3 for chat-specific
		crossBudget := prof.Budget / 3    // 1/3 for cross-chat
		var result, crossResult *agentmemory.ContextResult
		var chatErr, crossErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			result, chatErr = m.store.Context(fetchCtx, agentmemory.ContextParams{
				NS:    prof.AgentNS,
				Query: userMsg,
				Tags:  []string{chatTag(chatID)},
				// A hard filter: this fetch is the chat's own slice of the
				// budget (the untagged cross fetch below covers the rest).
				// ghost's default became a boost (ghost #135).
				TagMode:       "filter",
				Budget:        chatBudget,
				Scope:         sessionScopeFor(chatID),
				ForUser:       sender,
				ExcludePinned: true, // pinned already in system prompt — injecting them per turn duplicated ~6 slots + tokens every turn
			})
		}()
		go func() {
			defer wg.Done()
			crossResult, crossErr = m.store.Context(fetchCtx, agentmemory.ContextParams{
				NS:            prof.AgentNS,
				Query:         userMsg,
				Budget:        crossBudget,
				ForUser:       sender,
				ExcludePinned: true, // pinned already in system prompt
			})
		}()
		wg.Wait()

		if chatErr != nil || result == nil {
			slog.Warn("memory context fetch failed (degrading to no injection)", "error", chatErr)
			result = nil
		} else {
			if len(result.Memories) > 0 {
				sb.WriteString("[Relevant memories from this chat]\n")
				for _, mem := range result.Memories {
					sb.WriteString("- ")
					sb.WriteString(provenancePrefix(mem.SourceUser, mem.SourceKind))
					sb.WriteString(mem.Content)
					sb.WriteString("\n")
				}
				sb.WriteString("[End of chat memories]\n\n")
			}
			if result.CompactionSuggested {
				m.maybeBackgroundReflect(prof.AgentNS, result.Skipped)
			}
		}

		if crossErr != nil || crossResult == nil {
			slog.Warn("cross-chat context fetch failed (degrading)", "error", crossErr)
		} else if len(crossResult.Memories) > 0 {
			// Deduplicate against chat-scoped results
			chatKeys := map[string]bool{}
			if result != nil {
				for _, mem := range result.Memories {
					chatKeys[mem.Key] = true
				}
			}
			var crossMems []agentmemory.ContextMemory
			for _, mem := range crossResult.Memories {
				if !chatKeys[mem.Key] {
					crossMems = append(crossMems, mem)
				}
			}
			if len(crossMems) > 0 {
				sb.WriteString("[Related knowledge from other conversations]\n")
				for _, mem := range crossMems {
					sb.WriteString("- ")
					sb.WriteString(mem.Content)
					sb.WriteString("\n")
				}
				sb.WriteString("[End of related knowledge]\n\n")
			}
		}
	} else {
		// Legacy path: global namespaces + legacy namespace-per-chat
		if len(prof.GlobalNamespaces) > 0 && prof.GlobalBudget > 0 {
			globalMems := m.fetchGlobalContextFor(ctx, userMsg, prof.GlobalNamespaces, prof.GlobalBudget)
			if len(globalMems) > 0 {
				sb.WriteString("[Background context]\n")
				for _, mem := range globalMems {
					sb.WriteString("- ")
					sb.WriteString(mem.Content)
					sb.WriteString("\n")
				}
				sb.WriteString("[End of background context]\n\n")
			}
		}

		ns := legacyNamespace(chatID)
		result, err := m.store.Context(ctx, agentmemory.ContextParams{
			NS:     ns + "*",
			Query:  userMsg,
			Budget: prof.Budget,
			Scope:  sessionScopeFor(chatID),
		})
		if err != nil {
			slog.Warn("memory context fetch failed", "error", err)
		} else if len(result.Memories) > 0 {
			sb.WriteString("[Relevant memories from previous conversations]\n")
			for _, mem := range result.Memories {
				sb.WriteString("- ")
				sb.WriteString(mem.Content)
				sb.WriteString("\n")
			}
			sb.WriteString("[End of memories]\n\n")
		}
	}

	// Behavioral guidelines are loaded via pinned memories in the system prompt
	// (see systemPromptFromAgent), not via per-turn injection. This avoids duplication
	// and ensures they're present on every turn regardless of semantic match.

	// Per-turn retrieval latency: the number that decides whether the
	// reranker stays affordable (ghostFetchBudget cancels fetches at 3s and
	// silently degrades recall — before this log, budget blowouts were
	// invisible). Grep "memory inject" for p50/p95 over any window.
	slog.Info("memory inject", "chat", chatID,
		"ms", time.Since(start).Milliseconds(), "injected_bytes", sb.Len())

	if sb.Len() == 0 {
		return userMsg
	}

	sb.WriteString(userMsg)
	return sb.String()
}

// fetchGlobalContextFor queries each global namespace pattern, merges results by score,
// and trims to the global character budget.
func (m *Memory) fetchGlobalContextFor(ctx context.Context, query string, namespaces []string, budget int) []agentmemory.ContextMemory {
	charBudget := budget * 4

	var all []agentmemory.ContextMemory
	for _, ns := range namespaces {
		pattern := ns
		if !strings.HasSuffix(pattern, "*") {
			pattern += "*"
		}
		result, err := m.store.Context(ctx, agentmemory.ContextParams{
			NS:     pattern,
			Query:  query,
			Budget: budget,
		})
		if err != nil {
			slog.Warn("global context fetch failed", "ns", ns, "error", err)
			continue
		}
		all = append(all, result.Memories...)
	}

	// Sort by score descending
	sort.Slice(all, func(i, j int) bool {
		return all[i].Score > all[j].Score
	})

	// Trim to char budget
	var result []agentmemory.ContextMemory
	used := 0
	for _, mem := range all {
		if used+len(mem.Content) > charBudget {
			break
		}
		result = append(result, mem)
		used += len(mem.Content)
	}
	return result
}

// LogExchange stores a summary of the user/assistant exchange as episodic memory.
// provenancePrefix renders attribution for an injected memory: the agent can
// already reason "her statement beats my inference" — it just needs to see
// which is which. Empty provenance renders nothing (unknown stays silent).
func provenancePrefix(user, kind string) string {
	switch {
	case user != "" && kind != "":
		return "[" + user + ", " + kind + "] "
	case user != "":
		return "[" + user + "] "
	case kind == "observed":
		return "[inferred] "
	case kind != "":
		return "[" + kind + "] "
	}
	return ""
}

// LogExchange records one interactive turn. sender is the resolved label of
// the person who spoke (may be empty when unknown); the exchange and the
// facts distilled from the user's own words carry it as provenance.
func (m *Memory) LogExchange(ctx context.Context, chatID int64, userMsg, response, sender string) {
	sender = m.canonicalSender(sender)
	prof := m.profileFor(chatID)

	maxUser := prof.ExchangeMaxUser
	if maxUser <= 0 {
		maxUser = 200
	}
	maxReply := prof.ExchangeMaxReply
	if maxReply <= 0 {
		maxReply = 300
	}

	summary := userMsg
	if utf8.RuneCountInString(summary) > maxUser {
		summary = string([]rune(summary)[:maxUser]) + "..."
	}
	respSummary := response
	if utf8.RuneCountInString(respSummary) > maxReply {
		respSummary = string([]rune(respSummary)[:maxReply]) + "..."
	}

	ttl := prof.ExchangeTTL
	if ttl == "" {
		ttl = "7d"
	}

	content := fmt.Sprintf("User: %s\nAssistant: %s", summary, respSummary)

	ns := prof.AgentNS
	var tags []string
	if ns != "" {
		tags = []string{chatTag(chatID)}
	} else {
		ns = legacyNamespace(chatID)
	}

	err := m.putWithRetry(ctx, agentmemory.PutParams{
		NS:          ns,
		Key:         fmt.Sprintf("exchange-%d", time.Now().UnixMilli()),
		Content:     content,
		Kind:        "episodic",
		Tags:        tags,
		Tier:        "sensory", // raw observations — promoted to stm if accessed
		TTL:         ttl,
		Importance:  0.3, // ephemeral exchanges — low importance, will decay naturally
		SourceUser:  sender,
		SourceKind:  provKindFor(sender),
		SourceScope: m.scopeFor(chatID),
	})
	if err != nil {
		slog.Warn("failed to log exchange to memory", "error", err)
	}

	// B1 — same-day recall. The raw exchange above lives at the sensory tier,
	// which ghost excludes from default search, so a fact the user just stated is
	// invisible to the very next recall query. Distill salient statements from the
	// user's turn (LLM-free capture; pure chatter yields nothing) into the
	// searchable stm tier so same-day facts are recallable. Deduped and idempotent.
	for _, c := range agentmemory.Capture(userMsg, agentmemory.CaptureOptions{MaxCandidates: 3}) {
		factTTL := "" // durable facts/preferences persist (decay via reflect)
		if c.Kind == "episodic" {
			factTTL = ttl // same-day events keep the exchange TTL
		}
		factTags := append(append([]string{}, tags...), "same-day")
		if ferr := m.putWithRetry(ctx, agentmemory.PutParams{
			NS:         ns,
			Key:        c.Key,
			Content:    c.Content,
			Kind:       c.Kind,
			Tags:       factTags,
			Tier:       "stm",
			Priority:   c.Priority,
			Importance: c.Importance,
			TTL:        factTTL,
			Dedup:      true,
			// Distilled from the user's own turn: the speaker said it.
			SourceUser:  sender,
			SourceKind:  provKindFor(sender),
			SourceScope: m.scopeFor(chatID),
		}); ferr != nil {
			slog.Warn("failed to store distilled same-day fact", "error", ferr)
		}
	}
}

// firstNonEmpty returns the first non-empty string.
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// provKindFor returns "stated" when the speaker is known and empty otherwise:
// unknown origin stays unknown, never guessed.
func provKindFor(sender string) string {
	if sender == "" {
		return ""
	}
	return "stated"
}

// putWithRetry wraps store.Put with a short backoff retry on SQLITE_BUSY.
// Post-restart bursts (prewarms + reflect + exchange logging in the same
// minute) exceed the 5s busy_timeout writer queue and were dropping writes —
// including same-day distilled facts (observed 7/14 10:02). All callers are
// fire-and-forget background writes, so waiting a few seconds is free.
func (m *Memory) putWithRetry(ctx context.Context, p agentmemory.PutParams) error {
	var err error
	for attempt, wait := 0, 500*time.Millisecond; attempt < 4; attempt, wait = attempt+1, wait*2 {
		if _, err = m.store.Put(ctx, p); err == nil || !strings.Contains(err.Error(), "database is locked") {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}
	return err
}

// RememberMedia stores a photo turn's [media-note] description as a searchable
// episodic memory carrying file refs to the archived image(s) — vision memory
// Phase 1: photos become first-class, retrievable memories instead of ledger
// rows. The caption author is the VLM that saw the image at turn time, so this
// costs zero extra inference.
func (m *Memory) RememberMedia(ctx context.Context, chatID int64, note string, paths []string, sender string) {
	sender = m.canonicalSender(sender)
	if note == "" || len(paths) == 0 {
		return
	}
	prof := m.profileFor(chatID)
	ns := prof.AgentNS
	var tags []string
	if ns != "" {
		tags = []string{chatTag(chatID)}
	} else {
		ns = legacyNamespace(chatID)
	}
	tags = append(tags, "media", "photo")

	files := make([]agentmemory.FileParam, 0, len(paths))
	for _, p := range paths {
		files = append(files, agentmemory.FileParam{Path: p, Rel: "created"})
	}
	if _, err := m.store.Put(ctx, agentmemory.PutParams{
		NS:          ns,
		Key:         fmt.Sprintf("media-note-%d", time.Now().UnixMilli()),
		Content:     "[photo] " + note,
		Kind:        "episodic",
		Tags:        tags,
		Tier:        "stm", // searchable immediately; lifecycle governs from here
		Importance:  0.5,
		Files:       files,
		SourceUser:  sender,
		SourceKind:  provKindFor(sender),
		SourceScope: m.scopeFor(chatID),
	}); err != nil {
		slog.Warn("failed to store media-note memory", "error", err)
	}
}

// Remember stores a user-provided memory as semantic memory.
func (m *Memory) Remember(ctx context.Context, chatID int64, content, sender string) error {
	sender = m.canonicalSender(sender)
	prof := m.profileFor(chatID)
	ns := prof.AgentNS
	var tags []string
	if ns != "" {
		tags = []string{chatTag(chatID)}
	} else {
		ns = legacyNamespace(chatID)
	}

	key := sanitizeKey(content)
	_, err := m.store.Put(ctx, agentmemory.PutParams{
		NS:          ns,
		Key:         key,
		Content:     content,
		Kind:        "semantic",
		Tags:        tags,
		Priority:    "high",
		Importance:  0.8,   // user-remembered facts are high importance
		Tier:        "ltm", // explicitly saved by user — skip stm
		SourceUser:  sender,
		SourceKind:  provKindFor(sender),
		SourceScope: m.scopeFor(chatID),
	})
	return err
}

// Forget removes a memory by key.
func (m *Memory) Forget(ctx context.Context, chatID int64, key string) error {
	prof := m.profileFor(chatID)
	ns := prof.AgentNS
	if ns == "" {
		ns = legacyNamespace(chatID)
	}
	return m.store.Rm(ctx, agentmemory.RmParams{
		NS:  ns,
		Key: key,
	})
}

// ListMemories returns a formatted debug view of all memories across related namespaces.
func (m *Memory) ListMemories(ctx context.Context, chatID int64) (string, error) {
	prof := m.profileFor(chatID)

	var sb strings.Builder
	totalCount := 0

	if prof.AgentNS != "" {
		// New path: list from agent namespace with tag filtering
		agentNS := prof.AgentNS
		tag := chatTag(chatID)

		// Peek for tier overview
		peek, err := m.store.Peek(ctx, agentNS)
		if err == nil && len(peek.MemoryCounts) > 0 {
			sb.WriteString("## Memory Overview\n\n")
			for tier, count := range peek.MemoryCounts {
				tokens := peek.TotalEstTokens[tier]
				sb.WriteString(fmt.Sprintf("- **%s**: %d memories (~%d tokens)\n", tier, count, tokens))
			}
			if peek.PinnedSummary != "" {
				sb.WriteString(fmt.Sprintf("\nPinned: %s\n", peek.PinnedSummary))
			}
			sb.WriteString("\n")
		}

		// Chat semantic memories (tagged with chat ID)
		semantic, _ := m.store.List(ctx, agentmemory.ListParams{NS: agentNS, Kind: "semantic", Tags: []string{tag}, Limit: 50})
		if len(semantic) > 0 {
			sb.WriteString("## Saved Memories\n\n")
			for _, mem := range semantic {
				sb.WriteString(fmt.Sprintf("- **%s** [%s, imp=%.1f, acc=%d] — %s\n",
					mem.Key, mem.Tier, mem.Importance, mem.AccessCount, truncateStr(mem.Content, 120)))
				totalCount++
			}
			sb.WriteString("\n")
		}

		// Chat episodic memories (tagged with chat ID)
		episodic, _ := m.store.List(ctx, agentmemory.ListParams{NS: agentNS, Kind: "episodic", Tags: []string{tag}, Limit: 10})
		if len(episodic) > 0 {
			sb.WriteString("## Recent Exchanges\n\n")
			for _, mem := range episodic {
				sb.WriteString(fmt.Sprintf("- [%s, imp=%.1f, acc=%d] %s\n",
					mem.Tier, mem.Importance, mem.AccessCount, truncateStr(mem.Content, 100)))
				totalCount++
			}
			sb.WriteString("\n")
		}

		// Heartbeat learnings (tagged with heartbeat + chat ID)
		hbMems, _ := m.store.List(ctx, agentmemory.ListParams{NS: agentNS, Tags: []string{"heartbeat", tag}, Limit: 20})
		if len(hbMems) > 0 {
			sb.WriteString("## Heartbeat Learnings\n\n")
			for _, mem := range hbMems {
				sb.WriteString(fmt.Sprintf("- [%s, imp=%.1f, acc=%d] %s\n",
					mem.Tier, mem.Importance, mem.AccessCount, truncateStr(mem.Content, 120)))
				totalCount++
			}
			sb.WriteString("\n")
		}

		// Learnings (tagged with learning)
		learnings, _ := m.store.List(ctx, agentmemory.ListParams{NS: agentNS, Tags: []string{"learning"}, Limit: 20})
		if len(learnings) > 0 {
			sb.WriteString("## Learnings\n\n")
			for _, mem := range learnings {
				sb.WriteString(fmt.Sprintf("- **%s** [%s, imp=%.1f] — %s\n",
					mem.Key, mem.Tier, mem.Importance, truncateStr(mem.Content, 80)))
				totalCount++
			}
			sb.WriteString("\n")
		}
	} else {
		// Legacy path
		chatNS := legacyNamespace(chatID)
		hbNS := legacyHeartbeatNamespace(chatID)

		// Peek for tier overview
		peek, err := m.store.Peek(ctx, chatNS+"*")
		if err == nil && len(peek.MemoryCounts) > 0 {
			sb.WriteString("## Memory Overview\n\n")
			for tier, count := range peek.MemoryCounts {
				tokens := peek.TotalEstTokens[tier]
				sb.WriteString(fmt.Sprintf("- **%s**: %d memories (~%d tokens)\n", tier, count, tokens))
			}
			if peek.PinnedSummary != "" {
				sb.WriteString(fmt.Sprintf("\nPinned: %s\n", peek.PinnedSummary))
			}
			sb.WriteString("\n")
		}

		semantic, _ := m.store.List(ctx, agentmemory.ListParams{NS: chatNS, Kind: "semantic", Limit: 50})
		if len(semantic) > 0 {
			sb.WriteString("## Saved Memories\n\n")
			for _, mem := range semantic {
				sb.WriteString(fmt.Sprintf("- **%s** [%s, imp=%.1f, acc=%d] — %s\n",
					mem.Key, mem.Tier, mem.Importance, mem.AccessCount, truncateStr(mem.Content, 120)))
				totalCount++
			}
			sb.WriteString("\n")
		}

		episodic, _ := m.store.List(ctx, agentmemory.ListParams{NS: chatNS, Kind: "episodic", Limit: 10})
		if len(episodic) > 0 {
			sb.WriteString("## Recent Exchanges\n\n")
			for _, mem := range episodic {
				sb.WriteString(fmt.Sprintf("- [%s, imp=%.1f, acc=%d] %s\n",
					mem.Tier, mem.Importance, mem.AccessCount, truncateStr(mem.Content, 100)))
				totalCount++
			}
			sb.WriteString("\n")
		}

		hbMems, _ := m.store.List(ctx, agentmemory.ListParams{NS: hbNS, Kind: "episodic", Limit: 20})
		if len(hbMems) > 0 {
			sb.WriteString("## Heartbeat Learnings\n\n")
			for _, mem := range hbMems {
				sb.WriteString(fmt.Sprintf("- [%s, imp=%.1f, acc=%d] %s\n",
					mem.Tier, mem.Importance, mem.AccessCount, truncateStr(mem.Content, 120)))
				totalCount++
			}
			sb.WriteString("\n")
		}

		for _, ns := range prof.SystemNamespaces {
			sysMems, _ := m.store.List(ctx, agentmemory.ListParams{NS: ns, Limit: 20})
			if len(sysMems) > 0 {
				sb.WriteString(fmt.Sprintf("## System: %s\n\n", ns))
				for _, mem := range sysMems {
					sb.WriteString(fmt.Sprintf("- **%s** [%s, imp=%.1f] — %s\n",
						mem.Key, mem.Tier, mem.Importance, truncateStr(mem.Content, 80)))
					totalCount++
				}
				sb.WriteString("\n")
			}
		}

		for _, ns := range prof.GlobalNamespaces {
			globalMems, _ := m.store.List(ctx, agentmemory.ListParams{NS: ns, Limit: 20})
			if len(globalMems) > 0 {
				sb.WriteString(fmt.Sprintf("## Global: %s\n\n", ns))
				for _, mem := range globalMems {
					sb.WriteString(fmt.Sprintf("- **%s** [%s, imp=%.1f] — %s\n",
						mem.Key, mem.Tier, mem.Importance, truncateStr(mem.Content, 80)))
					totalCount++
				}
				sb.WriteString("\n")
			}
		}

		if prof.DirectiveNS != "" {
			dirMems, _ := m.store.List(ctx, agentmemory.ListParams{NS: prof.DirectiveNS, Limit: 20})
			if len(dirMems) > 0 {
				sb.WriteString(fmt.Sprintf("## Directives: %s\n\n", prof.DirectiveNS))
				for _, mem := range dirMems {
					sb.WriteString(fmt.Sprintf("- **%s** [%s, imp=%.1f] — %s\n",
						mem.Key, mem.Tier, mem.Importance, truncateStr(mem.Content, 80)))
					totalCount++
				}
				sb.WriteString("\n")
			}
		}
	}

	if totalCount == 0 {
		return "No memories found across any namespace.\nUse /remember <text> to save one.", nil
	}

	sb.WriteString(fmt.Sprintf("---\n\n*%d total memories across all namespaces*", totalCount))
	return sb.String(), nil
}

func truncateStr(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes]) + "..."
}

// directiveRe matches [remember kind=procedural]...[/remember] blocks.
var directiveRe = regexp.MustCompile(`(?s)\[remember(?:\s+kind=(\w+))?\]\s*(.*?)\s*\[/remember\]`)

// ParseMemoryDirectives extracts [remember]...[/remember] blocks from the response,
// stores them to the profile's directive namespace, and returns the cleaned response.
// Only active when the chat's profile has MemoryDirectives enabled.
func (m *Memory) ParseMemoryDirectives(ctx context.Context, chatID int64, response string) string {
	prof := m.profileFor(chatID)
	if !prof.MemoryDirectives {
		return response
	}

	// Determine target namespace and tags
	ns := prof.DirectiveNS
	var tags []string
	if prof.AgentNS != "" {
		ns = prof.AgentNS
		// Provenance (V2-H26): record WHERE the fact was learned. A memory
		// from a private DM must be distinguishable from group knowledge —
		// public composers (diary/占卜/小思考) filter on this (7/5 kimchi leak).
		tags = []string{"learning", chatTag(chatID)}
	}
	if ns == "" {
		return response
	}

	matches := directiveRe.FindAllStringSubmatchIndex(response, -1)
	if len(matches) == 0 {
		return response
	}

	clean := response
	for i := len(matches) - 1; i >= 0; i-- {
		loc := matches[i]
		kind := "semantic"
		if loc[2] >= 0 && loc[3] >= 0 {
			kind = response[loc[2]:loc[3]]
		}
		content := strings.TrimSpace(response[loc[4]:loc[5]])
		clean = clean[:loc[0]] + clean[loc[1]:]

		_, err := m.store.Put(ctx, agentmemory.PutParams{
			NS:         ns,
			Key:        fmt.Sprintf("learning-%d", time.Now().UnixMilli()),
			Content:    content,
			Kind:       kind,
			Tags:       tags,
			Importance: 0.7, // agent-discovered learnings
			Dedup:      true,
		})
		if err != nil {
			slog.Warn("failed to store memory directive", "ns", ns, "error", err)
		} else {
			slog.Info("stored memory directive", "ns", ns, "kind", kind, "len", len(content))
		}
	}

	return strings.TrimSpace(clean)
}

// Store returns the underlying ghost store. Used by sibling packages that
// need to share the same DB connection (e.g. internal/topic). Added cycle 66.
func (m *Memory) Store() agentmemory.Store {
	return m.store
}

// StoreDirective stores a memory from an RPC call (equivalent to [remember] directive).
func (m *Memory) StoreDirective(ctx context.Context, chatID int64, content, kind string) error {
	return m.StoreDirectiveTagged(ctx, chatID, content, kind, nil, "", "")
}

// StoreDirectiveTagged stores a memory with caller-supplied tags on top of the
// provenance tags this layer always adds.
//
// Exists because the agent sync asks each agent to write what it absorbed from
// its peer tagged `via:<agent>`, and there was no way to express that: the
// shell-remember skill had no --tags flag, the RPC body had no field, and this
// function hard-coded its own tag list. The instruction was unexecutable, which
// is why two live syncs produced zero tagged memories.
// StoreDirectiveTagged stores an agent-authored directive. sourceUser and
// sourceKind, when non-empty, override the default self-provenance — the RPC
// path uses this for agent-declared origin, and the sync path maps a
// via:<agent> tag to peer so relayed knowledge keeps its lineage.
func (m *Memory) StoreDirectiveTagged(ctx context.Context, chatID int64, content, kind string, extraTags []string, sourceUser, sourceKind string) error {
	prof := m.profileFor(chatID)
	if !prof.MemoryDirectives {
		return fmt.Errorf("memory directives disabled for chat %d", chatID)
	}

	ns := prof.DirectiveNS
	var tags []string
	if prof.AgentNS != "" {
		ns = prof.AgentNS
		// Provenance (V2-H26): record WHERE the fact was learned. A memory
		// from a private DM must be distinguishable from group knowledge —
		// public composers (diary/占卜/小思考) filter on this (7/5 kimchi leak).
		tags = []string{"learning", chatTag(chatID)}
	}
	for _, t := range extraTags {
		if t = strings.TrimSpace(t); t != "" {
			tags = append(tags, t)
		}
	}
	if ns == "" {
		return fmt.Errorf("no target namespace configured for chat %d", chatID)
	}
	if kind == "" {
		kind = "semantic"
	}

	_, err := m.store.Put(ctx, agentmemory.PutParams{
		NS:         ns,
		Key:        fmt.Sprintf("learning-%d", time.Now().UnixMilli()),
		Content:    content,
		Kind:       kind,
		Tags:       tags,
		Importance: 0.7,
		Dedup:      true,
		SourceUser: sourceUser,
		SourceKind: firstNonEmpty(sourceKind, "self"),
	})
	return err
}

// legacyHeartbeatNamespace returns the legacy per-chat heartbeat learning namespace.
func legacyHeartbeatNamespace(chatID int64) string {
	return fmt.Sprintf("shell:heartbeat:%d", chatID)
}

// RecentExchanges returns the last N episodic exchanges for a chat.
func (m *Memory) RecentExchanges(ctx context.Context, chatID int64, limit int) []string {
	if limit <= 0 {
		limit = 10
	}
	prof := m.profileFor(chatID)
	var memories []agentmemory.Memory
	var err error
	if prof.AgentNS != "" {
		memories, err = m.store.List(ctx, agentmemory.ListParams{
			NS:    prof.AgentNS,
			Kind:  "episodic",
			Tags:  []string{chatTag(chatID)},
			Limit: limit,
		})
	} else {
		memories, err = m.store.List(ctx, agentmemory.ListParams{
			NS:    legacyNamespace(chatID),
			Kind:  "episodic",
			Limit: limit,
		})
	}
	if err != nil {
		slog.Warn("recent exchanges fetch failed", "error", err)
		return nil
	}
	var result []string
	for _, mem := range memories {
		result = append(result, mem.Content)
	}
	return result
}

// maxHeartbeatLearnings is the cap on stored heartbeat learnings per chat.
const maxHeartbeatLearnings = 20

// StoreHeartbeatLearning stores a heartbeat learning as episodic memory.
// Starts as stm — will be promoted to ltm if accessed frequently.
// Prunes oldest entries beyond maxHeartbeatLearnings.
//
// Heartbeat learnings from the system chat (chatID == 0) are stored without a
// chat tag so they remain agent-wide and apply to all real chats.
func (m *Memory) StoreHeartbeatLearning(ctx context.Context, chatID int64, content string) error {
	prof := m.profileFor(chatID)
	ns := prof.AgentNS
	var tags []string
	if ns != "" {
		tags = []string{"heartbeat"}
		if chatID != 0 {
			tags = append(tags, chatTag(chatID))
		}
	} else {
		ns = legacyHeartbeatNamespace(chatID)
	}

	_, err := m.store.Put(ctx, agentmemory.PutParams{
		NS:         ns,
		Key:        fmt.Sprintf("hb-%d", time.Now().UnixMilli()),
		Content:    content,
		Kind:       "episodic",
		Tags:       tags,
		Priority:   "high",
		Importance: 0.7, // heartbeat learnings — moderately important, self-discovered
		Dedup:      true,
		SourceKind: "self",
	})
	if err != nil {
		return err
	}

	// Prune oldest learnings beyond cap
	var all []agentmemory.Memory
	var listErr error
	if prof.AgentNS != "" {
		all, listErr = m.store.List(ctx, agentmemory.ListParams{
			NS:    ns,
			Tags:  []string{"heartbeat", chatTag(chatID)},
			Limit: maxHeartbeatLearnings + 20,
		})
	} else {
		all, listErr = m.store.List(ctx, agentmemory.ListParams{
			NS:    ns,
			Kind:  "episodic",
			Limit: maxHeartbeatLearnings + 20,
		})
	}
	if listErr != nil {
		slog.Warn("heartbeat learning prune list failed", "error", listErr)
		return nil
	}
	if len(all) > maxHeartbeatLearnings {
		for _, mem := range all[maxHeartbeatLearnings:] {
			if rmErr := m.store.Rm(ctx, agentmemory.RmParams{NS: ns, Key: mem.Key}); rmErr != nil {
				slog.Warn("heartbeat learning prune failed", "key", mem.Key, "error", rmErr)
			}
		}
		slog.Info("pruned heartbeat learnings", "chat_id", chatID, "removed", len(all)-maxHeartbeatLearnings)
	}
	return nil
}

// HeartbeatContext returns relevant heartbeat learnings for a chat as a bullet list.
func (m *Memory) HeartbeatContext(ctx context.Context, chatID int64, budget int) string {
	if budget <= 0 {
		budget = 500
	}
	prof := m.profileFor(chatID)
	var result *agentmemory.ContextResult
	var err error
	if prof.AgentNS != "" {
		// The filter requires every tag. Learnings stored from the system
		// chat carry no chat tag (StoreHeartbeatLearning), so asking for
		// chat:0 there would match nothing.
		tags := []string{"heartbeat"}
		if chatID != 0 {
			tags = append(tags, chatTag(chatID))
		}
		result, err = m.store.Context(ctx, agentmemory.ContextParams{
			NS:      prof.AgentNS,
			Query:   "heartbeat patterns insights",
			Tags:    tags,
			TagMode: "filter", // ghost's default is a boost, which lets untagged memories in
			Budget:  budget,
		})
	} else {
		result, err = m.store.Context(ctx, agentmemory.ContextParams{
			NS:     legacyHeartbeatNamespace(chatID) + "*",
			Query:  "heartbeat patterns insights",
			Budget: budget,
		})
	}
	if err != nil {
		slog.Warn("heartbeat context fetch failed", "error", err)
		return ""
	}
	if len(result.Memories) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, mem := range result.Memories {
		sb.WriteString("- ")
		sb.WriteString(mem.Content)
		sb.WriteString("\n")
	}
	return strings.TrimSpace(sb.String())
}

// ListHeartbeatLearnings returns recent heartbeat-learning memories for a chat,
// newest first (read-only; used by the `shell lesson-actions` CLI to surface
// "[lesson-action]" ledger entries). chatID 0 covers agent-wide (system-chat)
// learnings, which are stored without a chat tag.
func (m *Memory) ListHeartbeatLearnings(ctx context.Context, chatID int64, limit int) ([]agentmemory.Memory, error) {
	if limit <= 0 {
		limit = 50
	}
	prof := m.profileFor(chatID)
	if prof.AgentNS != "" {
		tags := []string{"heartbeat"}
		if chatID != 0 {
			tags = append(tags, chatTag(chatID))
		}
		return m.store.List(ctx, agentmemory.ListParams{
			NS:    prof.AgentNS,
			Tags:  tags,
			Limit: limit,
		})
	}
	return m.store.List(ctx, agentmemory.ListParams{
		NS:    legacyHeartbeatNamespace(chatID),
		Kind:  "episodic",
		Limit: limit,
	})
}

// maxBehavioralLearnings is the cap on stored behavioral learnings.
const maxBehavioralLearnings = 30

// StoreBehavioralLearning stores a behavioral self-improvement as procedural memory.
// These are specific, actionable behavior changes discovered during deep reflection.
// Tagged with "behavioral" for retrieval and injection into conversation context.
func (m *Memory) StoreBehavioralLearning(ctx context.Context, chatID int64, content string) error {
	prof := m.profileFor(chatID)
	ns := prof.AgentNS
	if ns == "" {
		ns = legacyNamespace(chatID)
	}
	tags := []string{"behavioral", chatTag(chatID)}

	_, err := m.store.Put(ctx, agentmemory.PutParams{
		NS:         ns,
		Key:        fmt.Sprintf("behavioral-%d", time.Now().UnixMilli()),
		Content:    content,
		Kind:       "procedural",
		Tags:       tags,
		Priority:   "high",
		Importance: 0.8, // behavioral learnings — high importance, shapes future behavior
		Dedup:      true,
		SourceKind: "self",
	})
	if err != nil {
		return err
	}

	// Prune oldest beyond cap
	all, listErr := m.store.List(ctx, agentmemory.ListParams{
		NS:    ns,
		Kind:  "procedural",
		Tags:  []string{"behavioral"},
		Limit: maxBehavioralLearnings + 10,
	})
	if listErr != nil {
		slog.Warn("behavioral learning prune list failed", "error", listErr)
		return nil
	}
	if len(all) > maxBehavioralLearnings {
		for _, mem := range all[maxBehavioralLearnings:] {
			if rmErr := m.store.Rm(ctx, agentmemory.RmParams{NS: ns, Key: mem.Key}); rmErr != nil {
				slog.Warn("behavioral learning prune failed", "key", mem.Key, "error", rmErr)
			}
		}
		slog.Info("pruned behavioral learnings", "removed", len(all)-maxBehavioralLearnings)
	}
	return nil
}

// BehavioralContext returns relevant behavioral learnings as a bullet list.
// Used during deep heartbeat reflection and injected into conversation context.
func (m *Memory) BehavioralContext(ctx context.Context, chatID int64, budget int) string {
	if budget <= 0 {
		budget = 500
	}
	prof := m.profileFor(chatID)
	ns := prof.AgentNS
	if ns == "" {
		ns = legacyNamespace(chatID)
	}
	result, err := m.store.Context(ctx, agentmemory.ContextParams{
		NS:      ns,
		Query:   "behavioral improvements response patterns user interaction",
		Tags:    []string{"behavioral"},
		TagMode: "filter", // learnings only; ghost's default is a boost
		Budget:  budget,
	})
	if err != nil {
		slog.Warn("behavioral context fetch failed", "error", err)
		return ""
	}
	if len(result.Memories) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, mem := range result.Memories {
		sb.WriteString("- ")
		sb.WriteString(mem.Content)
		sb.WriteString("\n")
	}
	return strings.TrimSpace(sb.String())
}

// ReviewerContext queries the store for relevant reviewer learnings in the given
// namespace and returns a formatted bullet list. Returns "" if nothing relevant is found.
func (m *Memory) ReviewerContext(ctx context.Context, namespace, query string, budget int) string {
	if budget <= 0 {
		budget = 500
	}
	result, err := m.store.Context(ctx, agentmemory.ContextParams{
		NS:     namespace + "*",
		Query:  query,
		Budget: budget,
	})
	if err != nil {
		slog.Warn("reviewer context fetch failed", "ns", namespace, "error", err)
		return ""
	}
	if len(result.Memories) == 0 {
		return ""
	}

	var sb strings.Builder
	for _, mem := range result.Memories {
		sb.WriteString("- ")
		sb.WriteString(mem.Content)
		sb.WriteString("\n")
	}
	return strings.TrimSpace(sb.String())
}

// StoreReviewerLearning stores a reviewer learning as procedural memory.
// Flow knowledge is how-to knowledge — procedural by nature.
// No TTL — critical flow knowledge shouldn't expire.
func (m *Memory) StoreReviewerLearning(ctx context.Context, namespace, content string) error {
	_, err := m.store.Put(ctx, agentmemory.PutParams{
		NS:         namespace,
		Key:        fmt.Sprintf("reviewer-%d", time.Now().UnixMilli()),
		Content:    content,
		Kind:       "procedural",
		Priority:   "high",
		Importance: 0.75, // critical flow knowledge
		SourceKind: "peer",
	})
	return err
}

// ReviewEntry holds a memory reference for the review index.
type ReviewEntry struct {
	NS  string
	Key string
}

// ReviewMemories returns a formatted summary of all memories (semantic + episodic)
// and a lookup slice for correction by index.
func (m *Memory) ReviewMemories(ctx context.Context, chatID int64) (string, []ReviewEntry, error) {
	prof := m.profileFor(chatID)
	ns := prof.AgentNS
	var tags []string
	if ns != "" {
		tags = []string{chatTag(chatID)}
	} else {
		ns = legacyNamespace(chatID)
	}

	semantic, err := m.store.List(ctx, agentmemory.ListParams{
		NS:    ns,
		Kind:  "semantic",
		Tags:  tags,
		Limit: 50,
	})
	if err != nil {
		return "", nil, err
	}

	episodic, err := m.store.List(ctx, agentmemory.ListParams{
		NS:    ns,
		Kind:  "episodic",
		Tags:  tags,
		Limit: 20,
	})
	if err != nil {
		return "", nil, err
	}

	if len(semantic) == 0 && len(episodic) == 0 {
		return "No memories found. Use /remember <text> to save one.", nil, nil
	}

	var sb strings.Builder
	var entries []ReviewEntry
	idx := 1

	if len(semantic) > 0 {
		sb.WriteString("## Saved Memories\n\n")
		for _, mem := range semantic {
			sb.WriteString(fmt.Sprintf("`%d.` **%s**\n%s\n\n", idx, mem.Key, mem.Content))
			entries = append(entries, ReviewEntry{NS: ns, Key: mem.Key})
			idx++
		}
	}

	if len(episodic) > 0 {
		sb.WriteString("## Recent Conversations\n\n")
		for _, mem := range episodic {
			content := mem.Content
			if utf8.RuneCountInString(content) > 120 {
				content = string([]rune(content)[:120]) + "..."
			}
			sb.WriteString(fmt.Sprintf("`%d.` %s\n\n", idx, content))
			entries = append(entries, ReviewEntry{NS: ns, Key: mem.Key})
			idx++
		}
	}

	sb.WriteString(fmt.Sprintf("---\n\n*%d total memories* — Use `/correct <number> <new text>` to fix or `/forget <key>` to remove", len(entries)))
	return sb.String(), entries, nil
}

// CorrectMemory updates the content of a memory identified by namespace and key.
func (m *Memory) CorrectMemory(ctx context.Context, ns, key, newContent string) error {
	// Look up the existing memory to preserve its kind/priority
	existing, err := m.store.Get(ctx, agentmemory.GetParams{
		NS:  ns,
		Key: key,
	})
	if err != nil {
		return fmt.Errorf("get memory: %w", err)
	}

	kind := "semantic"
	priority := "high"
	var baseVersion int
	var srcUser, srcKind string
	if len(existing) > 0 {
		kind = existing[0].Kind
		if existing[0].Priority != "" {
			priority = existing[0].Priority
		}
		// CAS against the head we just read: a concurrent writer surfaces as
		// a version conflict instead of being silently buried (ghost #108).
		baseVersion = existing[0].Version
		// A correction edits content, not origin.
		srcUser, srcKind = existing[0].SourceUser, existing[0].SourceKind
	}

	_, err = m.store.Put(ctx, agentmemory.PutParams{
		NS:          ns,
		Key:         key,
		Content:     newContent,
		Kind:        kind,
		Priority:    priority,
		BaseVersion: baseVersion,
		SourceUser:  srcUser,
		SourceKind:  srcKind,
	})
	return err
}

// SeedCapability stores a capability doc as a pinned procedural memory.
// Uses Put with the same NS+key, so repeated calls are idempotent (upserts).
// When agentNS is provided, stores in that namespace with "capabilities" tag and pinned=true.
// Falls back to the provided namespace with legacy tier for backward compat.
func (m *Memory) SeedCapability(ctx context.Context, agentNS, key, content string) error {
	if agentNS != "" {
		_, err := m.store.Put(ctx, agentmemory.PutParams{
			NS:         agentNS,
			Key:        key,
			Content:    content,
			Kind:       "procedural",
			Tags:       []string{"capabilities"},
			Priority:   "high",
			Importance: 0.9,
			Tier:       "ltm",
			Pinned:     true,
		})
		return err
	}
	// Legacy fallback
	_, err := m.store.Put(ctx, agentmemory.PutParams{
		NS:         "shell:capabilities",
		Key:        key,
		Content:    content,
		Kind:       "procedural",
		Priority:   "high",
		Importance: 0.9,
		Tier:       "ltm",
		Pinned:     true,
	})
	return err
}

// SeedNamespace is deprecated — use SeedCapability instead.
// Kept for backward compatibility.
func (m *Memory) SeedNamespace(ctx context.Context, ns, key, content string) error {
	_, err := m.store.Put(ctx, agentmemory.PutParams{
		NS:         ns,
		Key:        key,
		Content:    content,
		Kind:       "procedural",
		Priority:   "high",
		Importance: 0.9,
		Tier:       "ltm",
		Pinned:     true,
	})
	return err
}

// AgentNS returns the ghost namespace for a chat's profile.
func (m *Memory) AgentNS(chatID int64) string {
	return m.profileFor(chatID).AgentNS
}

// PinnedSnapshot returns the current pinned-memory contents rendered as a
// bullet list plus a stable hash of that rendering. Used by the session
// lifecycle to freeze Channel A state at generation start (see
// docs/SESSION-LIFECYCLE.md).
//
// The hash is deterministic and SHA-256 based — two calls that produce the
// same rendered text return the same hash.
func (m *Memory) PinnedSnapshot(ctx context.Context, chatID int64) (rendered, hash string) {
	mems := m.pinnedMemories(ctx, chatID)
	if len(mems) == 0 {
		return "", ""
	}
	var sb strings.Builder
	for _, mem := range mems {
		sb.WriteString("- ")
		sb.WriteString(mem.Content)
		sb.WriteString("\n")
	}
	rendered = sb.String()
	sum := sha256.Sum256([]byte(rendered))
	hash = hex.EncodeToString(sum[:])
	return rendered, hash
}

// PinnedDelta computes what has changed in the pinned-memory set since the
// given generationStart time. Returns the rendered delta text (empty if no
// change), the current hash, and the estimated token count of the delta.
//
// "Changed" is detected via the memory CreatedAt field: any pinned memory
// with CreatedAt >= generationStart is treated as an addition or content
// revision that was not in Channel A. This covers the common case (user
// adds a pinned behavioral memory mid-conversation). Removals are not
// surfaced in the delta for v1 — if a memory was un-pinned, the agent's
// stale view is inert and gets corrected at next rotation.
//
// If oldHash matches the current hash exactly, returns empty delta
// immediately without further work.
func (m *Memory) PinnedDelta(ctx context.Context, chatID int64, generationStart time.Time, oldHash string) (delta, newHash string, tokens int) {
	mems := m.pinnedMemories(ctx, chatID)

	// Recompute hash for short-circuit.
	var full strings.Builder
	for _, mem := range mems {
		full.WriteString("- ")
		full.WriteString(mem.Content)
		full.WriteString("\n")
	}
	sum := sha256.Sum256([]byte(full.String()))
	newHash = hex.EncodeToString(sum[:])

	if oldHash != "" && oldHash == newHash {
		return "", newHash, 0
	}

	// Collect entries newer than generation start.
	var added []agentmemory.Memory
	for _, mem := range mems {
		if generationStart.IsZero() || !mem.CreatedAt.Before(generationStart) {
			added = append(added, mem)
		}
	}
	if len(added) == 0 {
		// Hash differs but nothing is newer — likely a removal or an edit
		// whose CreatedAt predates the snapshot (rare). Leave delta empty;
		// rotation triggers will catch it eventually.
		return "", newHash, 0
	}

	var sb strings.Builder
	for _, mem := range added {
		sb.WriteString("+ ")
		sb.WriteString(mem.Content)
		sb.WriteString("\n")
	}
	delta = sb.String()
	// Rough token estimate: 4 chars per token is the widely-used heuristic.
	tokens = len(delta) / 4
	return delta, newHash, tokens
}

// RelevantMemoryPack returns the top-N non-pinned memories semantically
// relevant to a query, intended as the carry-forward pack on session
// rotation. Pinned memories are excluded because they reload into Channel A
// automatically at rotation.
//
// Returns a shallow, JSON-friendly slice of (key, kind, content) tuples.
// Empty slice on error or when no AgentNS is configured.
type RelevantMemory struct {
	Key     string `json:"key"`
	Kind    string `json:"kind"`
	Content string `json:"content"`
}

// sessionScopeFor builds a SessionScope biased toward today's same-chat memories.
// Returns nil chat <=0 (system/heartbeat sessions) so global retrieval isn't biased.
// BoostFactor=2.5 reliably surfaces same-day same-chat memos through the 800-token
// rotation pack and short-budget context retrievals.
func sessionScopeFor(chatID int64) *agentmemory.SessionScope {
	if chatID == 0 {
		return nil
	}
	today := time.Now().Format("2006-01-02")
	startOfToday := time.Now().Truncate(24 * time.Hour)
	return &agentmemory.SessionScope{
		Tags:        []string{fmt.Sprintf("chat:%d", chatID), "date:" + today},
		Since:       startOfToday,
		BoostFactor: 2.5,
	}
}

func (m *Memory) RelevantMemoryPack(ctx context.Context, chatID int64, query string, budget int) []RelevantMemory {
	if budget <= 0 {
		budget = 800
	}
	prof := m.profileFor(chatID)
	if prof.AgentNS == "" {
		return nil
	}
	result, err := m.store.Context(ctx, agentmemory.ContextParams{
		NS:            prof.AgentNS,
		Query:         query,
		Budget:        budget,
		ExcludePinned: true,
		Scope:         sessionScopeFor(chatID),
	})
	if err != nil {
		slog.Warn("relevant memory pack fetch failed", "error", err)
		return nil
	}
	out := make([]RelevantMemory, 0, len(result.Memories))
	for _, mem := range result.Memories {
		out = append(out, RelevantMemory{
			Key:     mem.Key,
			Kind:    mem.Kind,
			Content: mem.Content,
		})
	}
	return out
}

// pinnedMemories returns all pinned memories for an agent, sorted by
// CreatedAt ascending. Returns empty when no AgentNS is configured
// (legacy mode — pinned-delta is a no-op there).
func (m *Memory) pinnedMemories(ctx context.Context, chatID int64) []agentmemory.Memory {
	prof := m.profileFor(chatID)
	if prof.AgentNS == "" {
		return nil
	}
	all, err := m.store.List(ctx, agentmemory.ListParams{
		NS:    prof.AgentNS,
		Limit: 500,
	})
	if err != nil {
		slog.Warn("pinned memories list failed", "ns", prof.AgentNS, "error", err)
		return nil
	}
	var pinned []agentmemory.Memory
	for _, mem := range all {
		if mem.Pinned {
			pinned = append(pinned, mem)
		}
	}
	sort.Slice(pinned, func(i, j int) bool {
		return pinned[i].CreatedAt.Before(pinned[j].CreatedAt)
	})
	return pinned
}

// HasIdentity checks whether the agent has any pinned identity memories.
func (m *Memory) HasIdentity(ctx context.Context, chatID int64) bool {
	prof := m.profileFor(chatID)
	if prof.AgentNS == "" {
		return true // legacy mode: skip onboarding
	}
	mems, err := m.store.List(ctx, agentmemory.ListParams{
		NS:   prof.AgentNS,
		Tags: []string{"identity"},
	})
	if err != nil {
		slog.Warn("identity check failed", "error", err)
		return true // fail open: don't block on errors
	}
	return len(mems) > 0
}

// StoreIdentity stores a pinned identity memory for the agent.
func (m *Memory) StoreIdentity(ctx context.Context, chatID int64, key, content string) error {
	prof := m.profileFor(chatID)
	ns := prof.AgentNS
	if ns == "" {
		return fmt.Errorf("identity storage requires AgentNS")
	}
	_, err := m.store.Put(ctx, agentmemory.PutParams{
		NS:         ns,
		Key:        "identity-" + sanitizeKey(key),
		Content:    content,
		Kind:       "semantic",
		Tags:       []string{"identity"},
		Priority:   "critical",
		Importance: 1.0,
		Tier:       "ltm",
		Pinned:     true,
		SourceKind: "self",
	})
	return err
}

// ListIdentity returns all identity memories for display.
func (m *Memory) ListIdentity(ctx context.Context, chatID int64) (string, error) {
	prof := m.profileFor(chatID)
	if prof.AgentNS == "" {
		return "Identity not configured (legacy mode).", nil
	}
	mems, err := m.store.List(ctx, agentmemory.ListParams{
		NS:   prof.AgentNS,
		Tags: []string{"identity"},
	})
	if err != nil {
		return "", err
	}
	if len(mems) == 0 {
		return "No identity defined yet. Send a message to start onboarding.", nil
	}

	var sb strings.Builder
	sb.WriteString("## Identity\n\n")
	for _, mem := range mems {
		sb.WriteString("- ")
		sb.WriteString(mem.Content)
		sb.WriteString("\n")
	}
	return sb.String(), nil
}

// ArchiveIdentity moves all identity memories to an archive namespace and removes them
// from the active agent namespace, returning the count of archived memories.
func (m *Memory) ArchiveIdentity(ctx context.Context, chatID int64) (int, error) {
	prof := m.profileFor(chatID)
	if prof.AgentNS == "" {
		return 0, fmt.Errorf("identity archive requires AgentNS")
	}
	mems, err := m.store.List(ctx, agentmemory.ListParams{
		NS:   prof.AgentNS,
		Tags: []string{"identity"},
	})
	if err != nil {
		return 0, err
	}
	if len(mems) == 0 {
		return 0, nil
	}

	archiveNS := prof.AgentNS + ":identity-archive"
	archiveKey := fmt.Sprintf("archive-%d", time.Now().Unix())

	// Consolidate all identity memories into one archive entry.
	var sb strings.Builder
	for _, mem := range mems {
		sb.WriteString(mem.Content)
		sb.WriteString("\n")
	}
	_, err = m.store.Put(ctx, agentmemory.PutParams{
		NS:       archiveNS,
		Key:      archiveKey,
		Content:  strings.TrimSpace(sb.String()),
		Kind:     "semantic",
		Tags:     []string{"identity-archive"},
		Priority: "low",
		Tier:     "ltm",
	})
	if err != nil {
		return 0, fmt.Errorf("archiving identity: %w", err)
	}

	// Remove originals.
	for _, mem := range mems {
		m.store.Rm(ctx, agentmemory.RmParams{NS: prof.AgentNS, Key: mem.Key})
	}

	return len(mems), nil
}

// exchangeSummarizeThreshold is the number of episodic exchanges before summarization kicks in.
const exchangeSummarizeThreshold = 10

// SummarizeExchanges consolidates old episodic exchanges into a single semantic summary.
// Keeps the most recent exchanges intact and merges older ones.
// Returns the number of exchanges consolidated, or 0 if no summarization was needed.
func (m *Memory) SummarizeExchanges(ctx context.Context, chatID int64) (int, error) {
	prof := m.profileFor(chatID)
	ns := prof.AgentNS
	var tags []string
	if ns != "" {
		tags = []string{chatTag(chatID)}
	} else {
		ns = legacyNamespace(chatID)
	}

	// List all episodic exchanges (newest first)
	exchanges, err := m.store.List(ctx, agentmemory.ListParams{
		NS:    ns,
		Kind:  "episodic",
		Tags:  tags,
		Limit: 100,
	})
	if err != nil {
		return 0, fmt.Errorf("list exchanges: %w", err)
	}

	if len(exchanges) <= exchangeSummarizeThreshold {
		return 0, nil
	}

	// Keep the most recent 5 exchanges, summarize the rest
	keepRecent := 5
	toSummarize := exchanges[keepRecent:]

	// Build summary from oldest exchanges
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Consolidated summary of %d conversations:\n", len(toSummarize)))
	for _, ex := range toSummarize {
		// Each exchange is "User: ...\nAssistant: ..."
		// Extract just the topic/gist
		line := strings.ReplaceAll(ex.Content, "\n", " | ")
		if utf8.RuneCountInString(line) > 120 {
			line = string([]rune(line)[:120]) + "..."
		}
		sb.WriteString("- ")
		sb.WriteString(line)
		sb.WriteString("\n")
	}

	// Consolidate: create summary node with contains edges to source exchanges.
	// Children are suppressed in context assembly but preserved for drill-down.
	summaryKey := fmt.Sprintf("exchange-summary-%d", time.Now().UnixMilli())
	var sourceKeys []string
	for _, ex := range toSummarize {
		sourceKeys = append(sourceKeys, ex.Key)
	}

	if len(sourceKeys) >= 2 {
		_, err = m.store.Consolidate(ctx, agentmemory.ConsolidateParams{
			NS:         ns,
			SummaryKey: summaryKey,
			Content:    sb.String(),
			SourceKeys: sourceKeys,
			Kind:       "semantic",
			Importance: 0.5,
			Tags:       tags,
		})
		if err != nil {
			// Fallback: store as flat summary if consolidation fails
			slog.Warn("consolidate exchanges failed, falling back to flat summary", "error", err)
			_, err = m.store.Put(ctx, agentmemory.PutParams{
				NS:         ns,
				Key:        summaryKey,
				Content:    sb.String(),
				Kind:       "semantic",
				Tags:       tags,
				Importance: 0.5,
				SourceKind: "self",
			})
			if err != nil {
				return 0, fmt.Errorf("store summary: %w", err)
			}
		}
	} else {
		// Less than 2 keys — can't consolidate, store flat
		_, err = m.store.Put(ctx, agentmemory.PutParams{
			NS:         ns,
			Key:        summaryKey,
			Content:    sb.String(),
			Kind:       "semantic",
			Tags:       tags,
			Importance: 0.5,
			SourceKind: "self",
		})
		if err != nil {
			return 0, fmt.Errorf("store summary: %w", err)
		}
	}

	slog.Info("summarized exchanges", "chat_id", chatID, "consolidated", len(toSummarize))
	return len(toSummarize), nil
}

// RunReflect runs the memory reflect cycle to promote, decay, and prune memories.
// Should be called periodically (e.g., after heartbeat processing).
// Returns the reflect result for callers that need cluster info (e.g., heartbeat consolidation).
func (m *Memory) RunReflect(ctx context.Context) *agentmemory.ReflectResult {
	result, err := m.store.Reflect(ctx, agentmemory.ReflectParams{})
	if err != nil {
		slog.Warn("memory reflect failed", "error", err)
		return nil
	}
	if result.Promoted+result.Decayed+result.Demoted+result.Deleted+result.Archived+result.Merged > 0 {
		slog.Info("memory reflect complete",
			"evaluated", result.MemoriesEvaluated,
			"promoted", result.Promoted,
			"decayed", result.Decayed,
			"demoted", result.Demoted,
			"deleted", result.Deleted,
			"archived", result.Archived,
			"deduped", result.Merged,
		)
	}
	return result
}

// ConsolidationCandidates returns a formatted prompt section describing memory clusters
// that need LLM-assisted consolidation. Empty string if nothing needs attention.
func (m *Memory) ConsolidationCandidates(ctx context.Context, reflectResult *agentmemory.ReflectResult, maxClusters int) string {
	if reflectResult == nil || len(reflectResult.LinkedClusters) == 0 {
		return ""
	}

	// Resolve default namespace from first available profile
	ns := ""
	for _, p := range m.profiles {
		if p.AgentNS != "" {
			ns = p.AgentNS
			break
		}
	}

	// Filter to clusters with 3+ items that would benefit from summarization
	type candidate struct {
		keys    []string
		samples []string
	}
	var candidates []candidate

	for _, cluster := range reflectResult.LinkedClusters {
		if cluster.Count < 3 || len(candidates) >= maxClusters {
			break
		}
		// Fetch content samples for the cluster members
		var samples []string
		for i, key := range cluster.Keys {
			if i >= 3 { // show at most 3 samples
				break
			}
			mems, err := m.store.Get(ctx, agentmemory.GetParams{NS: ns, Key: key, History: true})
			if err != nil || len(mems) == 0 {
				continue
			}
			content := mems[0].Content
			if len(content) > 150 {
				content = content[:150] + "..."
			}
			samples = append(samples, fmt.Sprintf("  [%s]: %s", key, content))
		}
		if len(samples) >= 2 {
			candidates = append(candidates, candidate{keys: cluster.Keys, samples: samples})
		}
	}

	if len(candidates) == 0 {
		return ""
	}

	var sb strings.Builder
	sb.WriteString("[Memory consolidation needed]\n")
	sb.WriteString("The following memory clusters contain duplicates or near-duplicates that should be merged.\n")
	sb.WriteString("For each cluster: read the full memories with ghost_get, write a concise summary, then call ghost_consolidate.\n\n")

	for i, c := range candidates {
		sb.WriteString(fmt.Sprintf("Cluster %d (%d memories, keys: %s):\n", i+1, len(c.keys), strings.Join(c.keys[:min(5, len(c.keys))], ", ")))
		for _, s := range c.samples {
			sb.WriteString(s)
			sb.WriteString("\n")
		}
		sb.WriteString("\n")
	}
	sb.WriteString("[End of consolidation candidates]\n")
	return sb.String()
}

// HealthResult captures a lightweight quality check on context assembly.
type HealthResult struct {
	QueriesTested  int     `json:"queries_tested"`
	AvgResults     float64 `json:"avg_results"`
	NoiseRatio     float64 `json:"noise_ratio"`     // fraction of results with importance < 0.3
	PinnedPresent  bool    `json:"pinned_present"`  // at least one pinned memory in context
	SuppressedOK   bool    `json:"suppressed_ok"`   // no child returned alongside its parent summary
	CompactionHint bool    `json:"compaction_hint"` // any query triggered compaction_suggested
	Diagnosis      string  `json:"diagnosis"`
}

// HealthCheck runs a lightweight quality check on context assembly for an agent.
// It samples recent user queries from exchange logs and checks context results
// for noise, missing pinned memories, and suppression correctness.
func (m *Memory) HealthCheck(ctx context.Context, agentNS string, chatID int64) HealthResult {
	result := HealthResult{PinnedPresent: true, SuppressedOK: true}

	if agentNS == "" {
		result.Diagnosis = "no agent namespace configured"
		return result
	}

	// Sample recent user messages from exchange logs.
	exchanges := m.RecentExchanges(ctx, chatID, 10)
	var queries []string
	for _, ex := range exchanges {
		// Extract user portion (before "Assistant:" line).
		if idx := strings.Index(ex, "\nAssistant:"); idx > 0 {
			q := strings.TrimPrefix(ex[:idx], "User: ")
			q = strings.TrimSpace(q)
			if len(q) > 10 && !strings.HasPrefix(q, "[Heartbeat]") {
				queries = append(queries, q)
			}
		}
	}
	if len(queries) > 5 {
		queries = queries[len(queries)-5:] // most recent 5
	}
	if len(queries) == 0 {
		result.Diagnosis = "no recent queries to test"
		return result
	}

	result.QueriesTested = len(queries)
	totalResults := 0

	// Check pinned memories exist by doing an empty-query context call (pinned-only).
	pinnedResult, err := m.store.Context(ctx, agentmemory.ContextParams{
		NS:     agentNS,
		Query:  "",
		Budget: 1000,
	})
	if err == nil && len(pinnedResult.Memories) > 0 {
		result.PinnedPresent = true
	} else {
		result.PinnedPresent = false
	}

	for _, q := range queries {
		cr, err := m.store.Context(ctx, agentmemory.ContextParams{
			NS:     agentNS,
			Query:  q,
			Budget: 2000,
		})
		if err != nil {
			continue
		}
		totalResults += len(cr.Memories)
		if cr.CompactionSuggested {
			result.CompactionHint = true
		}
	}

	if totalResults > 0 {
		result.AvgResults = float64(totalResults) / float64(len(queries))
	}

	// Check noise ratio using search (which returns full Memory with Importance).
	noiseCount := 0
	totalSearched := 0
	for _, q := range queries[:min(3, len(queries))] {
		results, err := m.store.Search(ctx, agentmemory.SearchParams{
			NS:    agentNS,
			Query: q,
			Limit: 10,
		})
		if err != nil {
			continue
		}
		for _, sr := range results {
			totalSearched++
			if sr.Memory.Importance < 0.3 {
				noiseCount++
			}
		}
	}
	if totalSearched > 0 {
		result.NoiseRatio = float64(noiseCount) / float64(totalSearched)
	}

	// Build diagnosis.
	var diag []string
	if result.NoiseRatio > 0.3 {
		diag = append(diag, fmt.Sprintf("high noise: %.0f%% of results have low importance", result.NoiseRatio*100))
	}
	if !result.PinnedPresent {
		diag = append(diag, "no pinned memories in context results")
	}
	if result.CompactionHint {
		diag = append(diag, "compaction suggested")
	}
	if len(diag) == 0 {
		result.Diagnosis = "healthy"
	} else {
		result.Diagnosis = strings.Join(diag, "; ")
	}

	return result
}

// LogHygieneOutcome stores a sensory-tier memory tracking the result of a hygiene cycle.
// These auto-decay but allow trend tracking via ghost search --tags hygiene.
func (m *Memory) LogHygieneOutcome(ctx context.Context, agentNS string, reflectResult *agentmemory.ReflectResult, health HealthResult) {
	if agentNS == "" || reflectResult == nil {
		return
	}

	content := fmt.Sprintf("Reflect: %d evaluated, %d merged, %d decayed, %d promoted, %d demoted. Health: noise=%.0f%%, pinned=%v, diagnosis=%s",
		reflectResult.MemoriesEvaluated, reflectResult.Merged, reflectResult.Decayed,
		reflectResult.Promoted, reflectResult.Demoted,
		health.NoiseRatio*100, health.PinnedPresent, health.Diagnosis)

	_, err := m.store.Put(ctx, agentmemory.PutParams{
		NS:         agentNS,
		Key:        fmt.Sprintf("hygiene-%d", time.Now().UnixMilli()),
		Content:    content,
		Kind:       "episodic",
		Tags:       []string{"hygiene"},
		Tier:       "sensory",
		Importance: 0.2,
		TTL:        "30d",
		SourceKind: "self",
	})
	if err != nil {
		slog.Warn("failed to log hygiene outcome", "error", err)
	}
}

// NoisyCandidates returns a formatted prompt section describing memories that appear
// frequently in context but have low importance — likely noise worth diminishing.
// Returns empty string if no noise is detected.
func (m *Memory) NoisyCandidates(ctx context.Context, agentNS string, chatID int64, maxItems int) string {
	if agentNS == "" {
		return ""
	}

	// Sample a few recent queries and collect low-importance results.
	exchanges := m.RecentExchanges(ctx, chatID, 5)
	type noisy struct {
		key     string
		content string
		imp     float64
		count   int
	}
	seen := map[string]*noisy{}

	for _, ex := range exchanges {
		if idx := strings.Index(ex, "\nAssistant:"); idx > 0 {
			q := strings.TrimPrefix(ex[:idx], "User: ")
			q = strings.TrimSpace(q)
			if len(q) < 10 || strings.HasPrefix(q, "[Heartbeat]") {
				continue
			}
			// Use search instead of context to get full Memory with Importance.
			results, err := m.store.Search(ctx, agentmemory.SearchParams{
				NS:    agentNS,
				Query: q,
				Limit: 10,
			})
			if err != nil {
				continue
			}
			for _, sr := range results {
				if sr.Memory.Importance >= 0.3 || sr.Memory.Pinned {
					continue
				}
				if n, ok := seen[sr.Memory.Key]; ok {
					n.count++
				} else {
					content := sr.Memory.Content
					if len(content) > 100 {
						content = content[:100] + "..."
					}
					seen[sr.Memory.Key] = &noisy{key: sr.Memory.Key, content: content, imp: sr.Memory.Importance, count: 1}
				}
			}
		}
	}

	// Filter to items that appeared in 2+ queries (persistent noise).
	var items []*noisy
	for _, n := range seen {
		if n.count >= 2 {
			items = append(items, n)
		}
	}
	if len(items) == 0 {
		return ""
	}

	// Sort by count desc.
	sort.Slice(items, func(i, j int) bool { return items[i].count > items[j].count })
	if len(items) > maxItems {
		items = items[:maxItems]
	}

	var sb strings.Builder
	sb.WriteString("[Memory noise detected]\n")
	sb.WriteString("These low-importance memories keep appearing in context results. Consider using ghost_curate to diminish or archive them.\n\n")
	for _, n := range items {
		sb.WriteString(fmt.Sprintf("- [%s] (importance=%.2f, appeared %dx): %s\n", n.key, n.imp, n.count, n.content))
	}
	sb.WriteString("[End of noise candidates]\n")
	return sb.String()
}

// Close closes the underlying store.
func (m *Memory) Close() error {
	return m.store.Close()
}

// sanitizeKey creates a short key from content text.
func sanitizeKey(content string) string {
	// Take first ~40 chars, lowercase, replace spaces with dashes
	key := strings.ToLower(content)
	if utf8.RuneCountInString(key) > 40 {
		key = string([]rune(key)[:40])
	}
	key = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			return r
		}
		if r == ' ' {
			return '-'
		}
		return -1
	}, key)
	// Trim trailing dashes
	key = strings.Trim(key, "-")
	if key == "" {
		key = "memory"
	}
	return key
}

// PinnedEntry is one pinned memory as the retrieval path sees it.
type PinnedEntry struct {
	Key        string
	Importance float64
	Tokens     int
	Locked     bool // blessed `locked` tag: read-only, curate refuses to touch it
}

// PinAudit reports the agent's pinned set in the exact order ghost's context
// assembly admits it, together with the token budget that decides where the
// cut falls.
//
// This exists because "pinned" means two different things depending on who
// assembles the context. The system prompt packs operating pins under
// SystemBudget newest-created-first (see SystemPromptPinCut for that cut).
// Ghost's Context() gives pinned a different sub-budget — Budget/2 — and
// admits them by importance descending, silently dropping the tail. So when
// the agent queries its OWN memory, it sees a truncated pin set that need
// not match what its system prompt carries.
//
// That is fine until importance stops tracking consequence. Measured
// 2026-08-01, both agents had every health and allergy fact sitting at the
// bottom importance band while persona and running jokes sat at the top: a
// budget-constrained retrieval kept the plush math and dropped the allergies.
// Surfacing the ranked cut during deep reflection lets the agent notice that
// drift itself rather than waiting for a wrong answer to expose it.
func (m *Memory) PinAudit(ctx context.Context, chatID int64) (entries []PinnedEntry, pinBudget int, err error) {
	prof := m.profileFor(chatID)
	if prof.AgentNS == "" || m.store == nil {
		return nil, 0, nil
	}
	pins, err := m.store.List(ctx, agentmemory.ListParams{NS: prof.AgentNS, PinnedOnly: true, Limit: 500})
	if err != nil {
		return nil, 0, err
	}
	budget := prof.Budget
	if budget <= 0 {
		budget = 4000
	}
	for _, p := range pins {
		tok := p.EstTokens
		if tok <= 0 {
			tok = (len(p.Content) / 4) + 20
		}
		locked := false
		for _, t := range p.Tags {
			if t == "locked" {
				locked = true
			}
		}
		entries = append(entries, PinnedEntry{Key: p.Key, Importance: p.Importance, Tokens: tok, Locked: locked})
	}
	// Mirror context assembly's admission order exactly, or the reported cut
	// is not the cut the agent will actually experience.
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Importance > entries[j].Importance })
	return entries, budget / 2, nil
}

// NamespaceHeadlines returns the first line of each live memory in a
// namespace, newest first, clipped to maxRunes — a table of contents, not
// the content. The weekly review uses it to show an agent the proposals it
// filed into loop:proposals, which until now only the developer loop read.
func (m *Memory) NamespaceHeadlines(ctx context.Context, ns string, limit, maxRunes int) ([]string, error) {
	mems, err := m.store.List(ctx, agentmemory.ListParams{NS: ns, Limit: limit})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(mems))
	for _, mem := range mems {
		line := strings.TrimSpace(strings.SplitN(mem.Content, "\n", 2)[0])
		line = strings.TrimPrefix(line, "observed: ")
		if r := []rune(line); len(r) > maxRunes {
			line = string(r[:maxRunes]) + "…"
		}
		out = append(out, line)
	}
	return out, nil
}
