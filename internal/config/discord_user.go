package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Roles a linked Discord person can hold.
//
// An owner may do everything. A member may talk to the agent, steer and stop
// a turn, answer a question and regenerate a reply, but may not use the
// commands that change the conversation or the machine for everyone
// (discord.OwnerOnlyCommand).
const (
	DiscordRoleOwner  = "owner"
	DiscordRoleMember = "member"
)

// DiscordUser is one linked person.
//
// In the config file it is either a bare number, the Telegram user id the
// person already has (the original form, still accepted, and an owner), or
// an object, a member unless it says owner:
//
//	"<discord id>": {"id": 42, "label": "Sam", "role": "member"}
//
// id is the person's stable id everywhere inside the bridge: labels, memory
// provenance, the allowlist. Leave it out for a person who has no Telegram
// account; their Discord id is then used, which cannot meet a Telegram id
// (see the snowflake floor in internal/discord).
type DiscordUser struct {
	ID    int64  `json:"id,omitempty"`
	Label string `json:"label,omitempty"`
	Role  string `json:"role,omitempty"`

	// invalid marks an entry that must not link anyone: a bare 0 or null,
	// or a record with a field this version does not know (a mistyped
	// "role" would otherwise be silently ignored).
	invalid bool
}

// Valid reports whether the entry may link a person.
func (u DiscordUser) Valid() bool { return !u.invalid }

// UnmarshalJSON accepts the bare-number form and the object form.
func (u *DiscordUser) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] != '{' {
		var id int64
		if err := json.Unmarshal(data, &id); err != nil {
			return fmt.Errorf("discord user: want a number or an object: %w", err)
		}
		// The form from before roles: that person was, and stays, an owner.
		// A bare 0 or null names nobody.
		*u = DiscordUser{ID: id, Role: DiscordRoleOwner, invalid: id == 0}
		return nil
	}
	var p struct {
		ID    int64  `json:"id"`
		Label string `json:"label"`
		Role  string `json:"role"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		// Not a reason to refuse the whole config: the entry is skipped
		// and logged where the links are built.
		*u = DiscordUser{invalid: true}
		return nil
	}
	*u = DiscordUser{ID: p.ID, Label: p.Label, Role: p.Role}
	return nil
}

// MarshalJSON keeps the bare-number form for an owner who has nothing else
// set, so a config that is read and written back does not change shape.
func (u DiscordUser) MarshalJSON() ([]byte, error) {
	if u.Label == "" && u.Role == DiscordRoleOwner && u.ID != 0 {
		return json.Marshal(u.ID)
	}
	return json.Marshal(struct {
		ID    int64  `json:"id,omitempty"`
		Label string `json:"label,omitempty"`
		Role  string `json:"role,omitempty"`
	}{u.ID, u.Label, u.Role})
}

// EffectiveRole is the role the person acts with. Owner must be written
// out (the bare-number form counts as written: UnmarshalJSON). A record with
// no role, or one that is not known, is a member: leaving something out or
// mistyping it must never grant more.
func (u DiscordUser) EffectiveRole() string {
	if strings.ToLower(strings.TrimSpace(u.Role)) == DiscordRoleOwner {
		return DiscordRoleOwner
	}
	return DiscordRoleMember
}

// ValidDiscordRole reports whether s names a role.
func ValidDiscordRole(s string) bool {
	return s == DiscordRoleOwner || s == DiscordRoleMember
}
