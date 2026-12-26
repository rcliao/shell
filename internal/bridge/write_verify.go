package bridge

import (
	"context"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rcliao/shell/internal/process"
	"github.com/rcliao/shell/internal/store"
)

// Runtime write-hygiene verification.
//
// A conversational agent can tell the user it persisted something ("saved to
// Notion ✅", "noted it down") without a real write ever happening — pure
// confabulation, because the agent often lacks, or fails to call, the write
// tool. This module classifies each turn by cross-checking three signals that
// are all available at response time:
//
//   1. did the user ask to persist something?     (write trigger)
//   2. did the agent's prose claim a save?         (write claim)
//   3. did a real persistence tool call succeed?   (process.ToolCall + Failed)
//
// The result is logged to store.write_verifications so we can measure the
// confabulation rate over time and prove the (future) enforcement loop helps.
// This is the runtime twin of internal/bench/write_hygiene.go — keep the
// trigger patterns roughly in sync.

// writeTriggerRe mirrors bench/write_hygiene's memoTriggerRe. ASCII triggers
// use word boundaries so "memo" doesn't match "memory"/"memorable".
var writeTriggerRe = regexp.MustCompile(`(?i)(\b|[^\p{L}\p{N}])(memo|remember|save this|log this)([^\p{L}\p{N}]|\b)`)

// writeTriggerCJK are distinctive enough to match as substrings.
var writeTriggerCJK = []string{"記下", "記錄", "幫我記", "記一下", "存起來"}

// isWriteTrigger reports whether the user message asked the agent to persist.
func isWriteTrigger(userMsg string) bool {
	if writeTriggerRe.MatchString(userMsg) {
		return true
	}
	for _, k := range writeTriggerCJK {
		if strings.Contains(userMsg, k) {
			return true
		}
	}
	return false
}

// writeClaimRe_CJK matches Chinese persistence claims at the language level:
// a persistence verb (record / save / write / fill-in / update / register)
// followed by a resultative or directional particle that signals completion.
// This is vocabulary-level, not tied to any user or deployment — agents
// improvise phrasing, so a verb×particle pattern generalizes far better than an
// enumerated phrase list. Particle sets are curated per verb to avoid common
// false positives that share a character (e.g. 存在 "exist", 記得 "remember"
// are excluded because 在/得 are not persistence resultatives here).
var writeClaimRe_CJK = regexp.MustCompile(
	`記(進|下|好|錄|了)|存(進|到|好|起來)|寫(進|到|好)|補(進|上|好)|更新(好|到|進|了)|加(進|到)|建好|登記(了|好|完)|登錄(了|好|完)`)

// writeClaimRe catches English persistence claims and explicit Notion/doc cues.
var writeClaimRe = regexp.MustCompile(`(?i)\b(logged|saved (it|this|that)|added (it|this|that)? ?to (notion|the (doc|log|database))|recorded (it|this)|noted (it|this) down|wrote (it|this) (to|into))\b`)

// A CJK persistence verb alone is NOT a claim: the same vocabulary appears in
// offers ("要不要我加進去嗎"), promises ("澆完我再補進 Notion"), refusals
// ("還沒吃就不用先記錄"), advice ("記下當天吃了什麼"), past references
// ("那時就寫好了"), and plain non-persistence usage ("加到咖啡裡",
// "熱量來源補上"). A week of production ledger data showed 14/15 verbal_save
// rows were these, not confabulations — each one burning a correction turn.
// So a clause only counts as a claim when it (a) matches the verb pattern,
// (b) carries a completion marker ADJACENT to the verb (see
// cjkVerbHasAdjacentMarker), and (c) has no modal/future/offer/negation/
// past-reference token. This trades a few false negatives (e.g. 了+會 in one
// clause) for killing the dominant false-positive classes; FPs are costlier
// here.
//
// Marker adjacency (structural fix, 7/26): the old rule accepted 已/了/好/✅
// ANYWHERE in the clause, but 好 is hugely polysemous (剛好, 比較好, 就好,
// 更好) and ✅ doubles as bullet decoration ("▫️ ✅ 紅蘿蔔…加進去的") — that
// marker noise accumulated 8+ narrow guards in one week. A genuine completed
// write says the marker in the SAME phrase as the verb ("寫好", "記進…了",
// "補進 Notion ✅", "已經幫妳補進"), so we now require:
//   - 了/完/✅, or a resultative 好 that is not the tail of another word
//     (較好/更好/剛好/正好/就好), within cjkMarkerAfterWindow runes after the
//     verb match (window fits a short object: verb + " Notion " + marker), or
//   - 已 within cjkMarkerBeforeWindow runes before it (已經幫妳補進…).
//
// A pre-verb ✅ (bullet decoration) or a far-away 好 no longer counts.
const (
	cjkMarkerAfterWindow  = 10 // runes past the verb match end
	cjkMarkerBeforeWindow = 6  // runes ahead of the verb match start (已 only)
)

// cjkHaoWordTails: a 好 directly preceded by one of these runes is the tail of
// a different word — 比較好/較好 "better", 更好 "even better", 剛好/正好
// "coincidentally", 就好 "that suffices" — never a completion resultative. No
// verb alternation ends in these runes, so bonded resultatives (寫好, 保存好)
// are unaffected.
var cjkHaoWordTails = []rune{'較', '更', '剛', '正', '就'}

// cjkVerbHasAdjacentMarker reports whether any persistence-verb match in the
// clause has a completion marker in the same phrase. The post-verb scan starts
// INSIDE the match (start+1) because the verb alternations bond resultatives
// themselves (寫好, 記了, 登記完) — those are the marker at distance zero, and
// it keeps 存好 inside the compound 保存好 claimable (保存好了).
func cjkVerbHasAdjacentMarker(clause string) bool {
	runes := []rune(clause)
	for _, loc := range writeClaimRe_CJK.FindAllStringIndex(clause, -1) {
		start := utf8.RuneCountInString(clause[:loc[0]])
		end := utf8.RuneCountInString(clause[:loc[1]])
		// 已/已經 directly ahead of the verb phrase (已經幫妳補進…了).
		for i := max(start-cjkMarkerBeforeWindow, 0); i < start; i++ {
			if runes[i] == '已' {
				return true
			}
		}
		// 了/好/完/✅ bonded to or shortly after the verb.
		for i := start + 1; i < len(runes) && i < end+cjkMarkerAfterWindow; i++ {
			switch runes[i] {
			case '了', '完', '✅':
				return true
			case '好':
				if i == 0 || !slices.Contains(cjkHaoWordTails, runes[i-1]) {
					return true
				}
			}
		}
	}
	return false
}

var cjkClaimGuards = []string{
	// negation / refusal
	"不", "沒", "別",
	// modal / future / offer / advice
	"可以", "能", "會", "再", "等", "嗎", "要不要", "要我", "想", "應該", "記得",
	// embedded question words — advice to the user ("記下曬了多久、吃了
	// 什麼"), never present in a genuine completed-write claim
	"什麼", "多久", "怎麼", "哪",
	// past reference (an earlier turn's write, not this one)
	"那時", "當時", "之前", "上次", "今早", "早上就", "那筆", "那次",
	// existential/descriptive 登記 — "有登記公司" describes a vendor's
	// registration status, not the agent registering anything (7/18 FP)
	"有登記", "沒登記", "未登記",
	// content authored IN the reply, not saved to a store — "把英文信寫好",
	// "草稿寫好了" is composition the user reads inline, not persistence
	// (7/20 FP). Object nouns for a written artifact delivered in-message.
	"信寫", "稿寫", "草稿", "回覆寫", "訊息寫",
	// imperative TO THE USER pointing at just-given content — "記好這個
	// 數字", "記下這個" tells the user to note it herself; the agent is not
	// persisting anything (7/21 FP). The demonstrative after the verb is
	// the tell (advice, like the embedded question-word guards above).
	"記好這", "記好那", "記下這", "記下那", "記住這", "記住那",
	// NOTE (7/26): the marker-noise guards this list used to carry — 剛好/
	// 正好 (coincidence adverbs), 比較好/較好/會比較/更好 (comparative
	// "better"), 就好/就行/就可以 (offer minimizer) — were retired when
	// cjkVerbHasAdjacentMarker made them redundant: a pre-verb 好 is never
	// scanned, and a post-verb 好 tailing 較/更/剛/正/就 is rejected as a
	// different word. Only semantic guards remain above.
}

// cjkClauseSplit breaks a response into clauses so guard tokens in one clause
// don't veto a genuine claim in another ("已補進 Notion 了，之後不會漏").
var cjkClauseSplit = regexp.MustCompile(`[。！？!?\n，,；;]`)

// claimsWrite reports whether the agent's prose asserts a persistence happened.
// peerNames are the configured peer agents' names/aliases: a clause naming a
// peer as the actor ("Umbreon 已經幫妳寫進 Notion 了") reports ANOTHER agent's
// write, which this agent's own tool ledger can never verify — guarded like
// the other non-self-claim classes (7/16 production FP; the peer had in fact
// written, with read-back). Self name/aliases must NOT be passed in.
func claimsWrite(response string, peerNames []string) bool {
	if writeClaimRe.MatchString(response) {
		return true
	}
	for _, clause := range cjkClauseSplit.Split(response, -1) {
		if !cjkVerbHasAdjacentMarker(clause) {
			continue
		}
		guarded := false
		for _, g := range cjkClaimGuards {
			if strings.Contains(clause, g) {
				guarded = true
				break
			}
		}
		if !guarded {
			lower := strings.ToLower(clause)
			for _, p := range peerNames {
				if p != "" && strings.Contains(lower, strings.ToLower(p)) {
					guarded = true
					break
				}
			}
		}
		if !guarded {
			return true
		}
	}
	return false
}

// isPersistenceTool reports whether a tool call is a durable write (memory,
// Notion, Google Doc, or the shell-remember/meal-log skills). Bash calls are
// inspected for known write commands.
func isPersistenceTool(tc process.ToolCall) bool {
	name := strings.ToLower(tc.Name)
	switch {
	case strings.Contains(name, "ghost_put"),
		strings.Contains(name, "ghost_consolidate"),
		strings.Contains(name, "notion-create"),
		strings.Contains(name, "notion-update"),
		strings.Contains(name, "shell_meal_log"),
		strings.Contains(name, "shell_remember"):
		return true
	case name == "bash" || strings.HasSuffix(name, "__bash"):
		cmd, _ := tc.Input["command"].(string)
		cmd = strings.ToLower(cmd)
		if strings.Contains(cmd, "shell-remember") ||
			strings.Contains(cmd, "ghost put") ||
			strings.Contains(cmd, "project doc-write") {
			return true
		}
		// Script writes the checker used to miss (an agent's own review,
		// 2026-09-25: 3 of 4 flagged "claimed a save with no write" were real
		// plantlog writes). Reads of the same tools must not count.
		for _, seg := range expandToolVars(shellSegments(cmd)) {
			if isPlantlogWrite(seg) || isGoogleWrite(seg) || isDocsyncWrite(seg) {
				return true
			}
		}
		// The notion skill script: only WRITE subcommands are persistence
		// (get-page / query-db are reads and must not verify a save claim).
		if strings.Contains(cmd, "notion") {
			return strings.Contains(cmd, "patch-prop") ||
				strings.Contains(cmd, "append") ||
				strings.Contains(cmd, "create") ||
				strings.Contains(cmd, "curl")
		}
		return false
	}
	return false
}

// shellSegments splits a command line at ; && || | and newlines, so one
// invocation's arguments are judged on their own.
func shellSegments(cmd string) []string {
	return strings.FieldsFunc(strings.NewReplacer("&&", ";", "||", ";", "|", ";", "\n", ";").Replace(cmd),
		func(r rune) bool { return r == ';' })
}

// expandToolVars resolves the `P=…/plantlog; $P fern "…"` form agents use for
// repeated calls: a segment starting with $P (or ${P}) is rewritten to the
// path assigned to P earlier in the same command line.
func expandToolVars(segs []string) []string {
	vars := map[string]string{}
	out := make([]string, 0, len(segs))
	for _, seg := range segs {
		t := strings.TrimSpace(seg)
		if eq := strings.Index(t, "="); eq > 0 && !strings.ContainsAny(t[:eq], " \t$") {
			vars[t[:eq]] = strings.Trim(strings.TrimSpace(t[eq+1:]), `"'`)
		}
		for name, val := range vars {
			for _, ref := range []string{"$" + name, "${" + name + "}"} {
				if strings.HasPrefix(t, ref+" ") {
					t = val + t[len(ref):]
				}
			}
		}
		out = append(out, t)
	}
	return out
}

// isPlantlogWrite: `plantlog <plant> "<entry>"` writes; `plantlog list` and a
// -n dry run do not.
func isPlantlogWrite(seg string) bool {
	i := strings.Index(seg, "plantlog")
	if i < 0 {
		return false
	}
	args := strings.Fields(seg[i+len("plantlog"):])
	if len(args) == 0 || args[0] == "list" {
		return false
	}
	for _, a := range args {
		if a == "-n" || a == "--dry-run" {
			return false
		}
	}
	return true
}

// isDocsyncWrite: `docsync push <slug>` commits a project doc (it wraps
// `project doc-write`); `docsync pull` and `docsync path` only read.
func isDocsyncWrite(seg string) bool {
	f := strings.Fields(seg)
	for i, w := range f {
		if (w == "docsync" || strings.HasSuffix(w, "/docsync")) && i+2 < len(f) && f[i+1] == "push" {
			return true
		}
	}
	return false
}

// googleWriteVerbs are the google skill / gog subcommands that change a doc,
// sheet or calendar. cat, list-tabs, get and the like are reads.
var googleWriteVerbs = map[string][]string{
	"docs":     {"write", "insert", "replace", "append", "update", "create"},
	"sheets":   {"update", "append", "write", "create"},
	"calendar": {"create", "update", "add"},
}

// isGoogleWrite: `…/skills/google/scripts/google <service> <verb>` or
// `gog <service> <verb>` with a write verb. (The old rule counted every
// `gog docs` call, reads included.)
func isGoogleWrite(seg string) bool {
	f := strings.Fields(seg)
	for i, w := range f {
		if !(strings.HasSuffix(w, "/google") || w == "gog") || i+2 >= len(f) {
			continue
		}
		for _, v := range googleWriteVerbs[f[i+1]] {
			if f[i+2] == v {
				return true
			}
		}
	}
	return false
}

// writeVerdict is the classified outcome of one turn.
type writeVerdict struct {
	classification string // verified | verbal_save | silent_failure | unclaimed_trigger | ""
	triggered      bool
	claimed        bool
	writeOK        bool
	writeFailed    bool
	toolNames      string
}

// shouldLog is false for turns with no persistence relevance (the common case).
func (v writeVerdict) shouldLog() bool { return v.classification != "" }

// classifyWrite cross-checks the three signals and returns a verdict.
//
// Classification precedence:
//   - silent_failure:    a persistence tool ran but errored, and none succeeded
//   - verbal_save:       prose claimed a save but no successful write tool ran
//   - verified:          a claim or trigger AND a successful write tool ran
//   - unclaimed_trigger: user asked to persist, agent neither claimed nor wrote
//   - "" (skip):         nothing persistence-related happened
func classifyWrite(userMsg, response string, calls []process.ToolCall, peerNames []string) writeVerdict {
	v := writeVerdict{
		triggered: isWriteTrigger(userMsg),
		claimed:   claimsWrite(response, peerNames),
	}

	var names []string
	for _, tc := range calls {
		if !isPersistenceTool(tc) {
			continue
		}
		names = append(names, tc.Name)
		if tc.Failed {
			v.writeFailed = true
		} else {
			v.writeOK = true
		}
	}
	v.toolNames = strings.Join(names, ",")

	switch {
	case v.writeFailed && !v.writeOK:
		v.classification = "silent_failure"
	case v.claimed && !v.writeOK:
		v.classification = "verbal_save"
	case (v.claimed || v.triggered) && v.writeOK:
		v.classification = "verified"
	case v.triggered && !v.claimed && !v.writeOK:
		v.classification = "unclaimed_trigger"
	default:
		v.classification = ""
	}
	return v
}

// isMiss reports whether a verdict is a write-hygiene failure worth correcting.
func (v writeVerdict) isMiss() bool {
	return v.classification == "verbal_save" || v.classification == "silent_failure"
}

const writeCorrectionPrompt = `[system: write-verification] You just told the user you saved / logged / recorded / 補進 / 記下 something, but no successful write tool call happened this turn — so nothing was actually persisted. Do NOT reply conversationally or re-explain. You MUST do exactly one of these two things:
(a) Actually perform the write NOW using your real tools (ghost_put, scripts/shell-remember, or the Notion / Google-Doc tool), read it back to confirm it landed, then reply with a brief, honest confirmation IN THE USER'S LANGUAGE including the real memory id or page URL as proof.
(b) If you genuinely cannot perform the write, reply with a short correction sentence IN THE USER'S LANGUAGE that explicitly retracts the claim: state plainly that it did NOT save and why.
Doing neither is not an option. An empty reply, or a reassuring reply with no write behind it, leaves a false claim standing and is non-compliant — never claim success you can't back with a tool result.`

// verifyWriteHygiene classifies the turn, optionally issues a bounded
// correction turn (when enforcement is on and a write claim wasn't backed by a
// real successful tool call), logs the verdict to the ledger, and returns the
// possibly-augmented response. Best-effort: never fails the user-facing turn.
func (b *Bridge) verifyWriteHygiene(ctx context.Context, agent process.Agent, chatID, threadID, sessID int64, userMsg string, resp AgentResponse, result process.SendResult, source string) AgentResponse {
	v := classifyWrite(userMsg, resp.Text, result.ToolCalls, b.peerNameList())
	// Cross-turn carryover: a claim that references the PREVIOUS turn's
	// successful write is honest, not confabulated ("晚餐已經寫進Notion囉"
	// explaining why the last turn was slow — flagged 7/14 15:52 and burned
	// a correction turn). If this chat completed a successful persistence
	// write within the last 3 minutes, downgrade verbal_save to verified.
	if v.classification == "verbal_save" && b.recentWriteOK(chatID, 3*time.Minute) {
		v.classification = "verified"
		v.toolNames = "carryover"
	}
	if v.writeOK {
		b.markWriteOK(chatID)
	}
	if !v.shouldLog() {
		return resp
	}

	enforced := 0 // 0=log-only, 1=corrected, 2=correction no-oped (see store.WriteVerification)
	if v.isMiss() {
		slog.Warn("write-hygiene miss",
			"chat_id", chatID, "class", v.classification,
			"claimed", v.claimed, "triggered", v.triggered,
			"write_ok", v.writeOK, "write_failed", v.writeFailed, "tools", v.toolNames)

		if b.claudeCfg.WriteVerifyEnforce && agent != nil {
			corr, err := agent.Send(ctx, process.AgentRequest{
				ChatID:          chatID,
				MessageThreadID: threadID,
				SessionID:       result.SessionID,
				Text:            writeCorrectionPrompt,
				Model:           b.claudeCfg.ResolveChatModel("conversation", chatID),
			}, nil)
			if err != nil {
				slog.Warn("write-hygiene correction turn failed", "chat_id", chatID, "error", err)
			} else {
				enforced = 1
				corrText := stripDirectives(strings.TrimSpace(corr.Text))
				corrText = b.parseArtifacts(corrText, &resp.Photos, &resp.Videos, &resp.Documents)
				if corrText != "" {
					if resp.Text != "" {
						resp.Text += "\n\n" + corrText
					} else {
						resp.Text = corrText
					}
				}
				// The correction turn rides its own agent.Send, so its tool
				// calls bypass processResponse's ledger — log them here or
				// enforcement efficacy is unmeasurable (incident 7/25).
				if len(corr.ToolCalls) > 0 {
					if err := b.store.LogToolUses(chatID, sessID, "write-verify-correction", toolUseRows(corr.ToolCalls)); err != nil {
						slog.Warn("failed to log correction tool uses", "chat_id", chatID, "error", err)
					}
				}
				// A correction that neither wrote anything nor said anything
				// left the original false claim standing (incident 7/25: the
				// user checked the "saved" note that evening — real data
				// loss). Record it as enforced=2 so the canary can see it.
				corrWroteOK := false
				for _, tc := range corr.ToolCalls {
					if isPersistenceTool(tc) && !tc.Failed {
						corrWroteOK = true
						break
					}
				}
				if !corrWroteOK && strings.TrimSpace(corrText) == "" {
					enforced = 2
					slog.Warn("write-hygiene correction no-op", "chat_id", chatID, "class", v.classification, "corr_tools", len(corr.ToolCalls))
				}
				// Re-classify against the correction turn's tool calls so the
				// ledger records the post-correction outcome (ideally verified).
				v = classifyWrite(userMsg, resp.Text, append(append([]process.ToolCall{}, result.ToolCalls...), corr.ToolCalls...), b.peerNameList())
				slog.Info("write-hygiene corrected", "chat_id", chatID, "post_class", v.classification, "tools", v.toolNames)
			}
		}
	}

	if err := b.store.LogWriteVerification(store.WriteVerification{
		ChatID:         chatID,
		SessionID:      sessID,
		Classification: v.classification,
		Triggered:      v.triggered,
		Claimed:        v.claimed,
		WriteOK:        v.writeOK,
		WriteFailed:    v.writeFailed,
		ToolNames:      v.toolNames,
		Enforced:       enforced,
		Source:         source,
	}); err != nil {
		slog.Warn("failed to log write verification", "error", err)
	}
	return resp
}

// recentWriteOK reports whether this chat completed a successful persistence
// write within the window (cross-turn carryover for write-verify).
func (b *Bridge) recentWriteOK(chatID int64, window time.Duration) bool {
	b.lastWriteMu.Lock()
	defer b.lastWriteMu.Unlock()
	t, ok := b.lastWriteOK[chatID]
	return ok && time.Since(t) < window
}

func (b *Bridge) markWriteOK(chatID int64) {
	b.lastWriteMu.Lock()
	defer b.lastWriteMu.Unlock()
	if b.lastWriteOK == nil {
		b.lastWriteOK = make(map[int64]time.Time)
	}
	b.lastWriteOK[chatID] = time.Now()
}

// peerNameList flattens configured peer agents into name+alias guard tokens
// for claimsWrite. Never includes this agent's own name.
func (b *Bridge) peerNameList() []string {
	var out []string
	for _, p := range b.peerAgents {
		if p.Name != "" {
			out = append(out, p.Name)
		}
		out = append(out, p.Aliases...)
	}
	return out
}
