package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
)

// SetDiscordUser returns a config file's JSON with one person linked under
// discord.users, replacing any link the Discord id already had.
//
// Only that entry changes: every other key keeps its value and its place.
// The file is rewritten by hand-walking its objects rather than through
// Config, because a round trip through the struct would drop keys this
// version does not know and fill in every default.
func SetDiscordUser(data []byte, discordID string, u DiscordUser) ([]byte, error) {
	if n, err := strconv.ParseInt(discordID, 10, 64); err != nil || n < 1e17 {
		return nil, fmt.Errorf("%q is not a Discord user id (a number of 17 digits or more)", discordID)
	}
	if u.Role != "" && !ValidDiscordRole(u.Role) {
		return nil, fmt.Errorf("unknown role %q (want %s or %s)", u.Role, DiscordRoleOwner, DiscordRoleMember)
	}
	top, err := parseObject(data)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	discord, err := parseObject(top.get("discord"))
	if err != nil {
		return nil, fmt.Errorf("config: discord: %w", err)
	}
	users, err := parseObject(discord.get("users"))
	if err != nil {
		return nil, fmt.Errorf("config: discord.users: %w", err)
	}
	val, err := json.Marshal(u)
	if err != nil {
		return nil, err
	}
	users.set(discordID, val)
	discord.set("users", users.bytes())
	top.set("discord", discord.bytes())

	var out bytes.Buffer
	if err := json.Indent(&out, top.bytes(), "", "  "); err != nil {
		return nil, err
	}
	out.WriteByte('\n')
	// What was written must load as what was asked for.
	var check Config
	if err := json.Unmarshal(out.Bytes(), &check); err != nil {
		return nil, fmt.Errorf("rewritten config does not parse: %w", err)
	}
	if got := check.Discord.Users[discordID]; !got.Valid() || got.ID != u.ID || got.Label != u.Label || got.EffectiveRole() != u.EffectiveRole() {
		return nil, fmt.Errorf("rewritten config holds %+v for %s, want %+v", got, discordID, u)
	}
	return out.Bytes(), nil
}

// object is a JSON object with its keys in file order.
type object struct {
	keys []string
	vals map[string]json.RawMessage
}

// parseObject reads a JSON object. Empty input or null is an empty object.
func parseObject(data []byte) (*object, error) {
	o := &object{vals: map[string]json.RawMessage{}}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		return o, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, fmt.Errorf("want a JSON object")
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := t.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		o.set(key, v)
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return o, nil
}

func (o *object) get(key string) json.RawMessage { return o.vals[key] }

func (o *object) set(key string, v json.RawMessage) {
	if _, ok := o.vals[key]; !ok {
		o.keys = append(o.keys, key)
	}
	o.vals[key] = v
}

func (o *object) bytes() []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		b.Write(kb)
		b.WriteByte(':')
		b.Write(o.vals[k])
	}
	b.WriteByte('}')
	return b.Bytes()
}
