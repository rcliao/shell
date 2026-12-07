package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDiscordUserAcceptsBothForms(t *testing.T) {
	var c DiscordConfig
	in := `{"users": {"300000000000000001": 42, "300000000000000002": {"label": "Sam", "role": "member"}, "300000000000000003": {"id": 7, "role": "Owner"}, "300000000000000004": {"role": "admn"}}}`
	if err := json.Unmarshal([]byte(in), &c); err != nil {
		t.Fatal(err)
	}
	old := c.Users["300000000000000001"]
	if old.ID != 42 || old.EffectiveRole() != DiscordRoleOwner {
		t.Fatalf("a bare number is the person linked before roles, an owner: %+v", old)
	}
	if m := c.Users["300000000000000002"]; m.ID != 0 || m.Label != "Sam" || m.EffectiveRole() != DiscordRoleMember {
		t.Fatalf("member record: %+v", m)
	}
	// Leaving something out, or mistyping a key, must never grant more or
	// link by accident.
	var slips map[string]DiscordUser
	if err := json.Unmarshal([]byte(`{"none": {"label": "Sam"}, "empty": {}, "typo": {"label": "Sam", "rol": "owner"}, "zero": 0, "null": null}`), &slips); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"none", "empty"} {
		if u := slips[k]; !u.Valid() || u.EffectiveRole() != DiscordRoleMember {
			t.Fatalf("%s: a record with no role is a member: %+v", k, u)
		}
	}
	for _, k := range []string{"typo", "zero", "null"} {
		if slips[k].Valid() {
			t.Fatalf("%s must not link anyone", k)
		}
	}
	if o := c.Users["300000000000000003"]; o.EffectiveRole() != DiscordRoleOwner {
		t.Fatalf("role is not case-sensitive: %+v", o)
	}
	if typo := c.Users["300000000000000004"]; typo.EffectiveRole() != DiscordRoleMember {
		t.Fatal("an unknown role must not grant owner")
	}
	if err := json.Unmarshal([]byte(`{"users": {"300000000000000001": "42"}}`), &c); err == nil {
		t.Fatal("a string is neither form")
	}
}

func TestDiscordUserWritesBackTheFormItHad(t *testing.T) {
	b, _ := json.Marshal(map[string]DiscordUser{"a": {ID: 42, Role: "owner"}, "b": {Label: "Sam", Role: "member"}, "c": {ID: 42}})
	if string(b) != `{"a":42,"b":{"label":"Sam","role":"member"},"c":{"id":42}}` {
		t.Fatalf("%s", b)
	}
}

func TestSetDiscordUserChangesOnlyThatEntry(t *testing.T) {
	in := `{
  "zeta": {"keep": [1, 2, 3], "big": 12345678901234567890},
  "discord": {"enabled": true, "users": {"300000000000000001": 42}, "steer": true},
  "unknown_key": "kept"
}`
	out, err := SetDiscordUser([]byte(in), "300000000000000002", DiscordUser{Label: "Sam", Role: "member"})
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, want := range []string{`"unknown_key": "kept"`, `12345678901234567890`, `"300000000000000001": 42`, `"steer": true`, `"label": "Sam"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %s in:\n%s", want, s)
		}
	}
	if z, d, u := strings.Index(s, "zeta"), strings.Index(s, `"discord"`), strings.Index(s, "unknown_key"); !(z < d && d < u) {
		t.Fatalf("key order changed:\n%s", s)
	}
	// Linking again replaces, and does not duplicate.
	out, err = SetDiscordUser(out, "300000000000000002", DiscordUser{Label: "Sam", Role: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(out), "300000000000000002") != 1 || !strings.Contains(string(out), `"role": "owner"`) {
		t.Fatalf("relink:\n%s", out)
	}
}

func TestSetDiscordUserOnAConfigWithNoDiscordSection(t *testing.T) {
	out, err := SetDiscordUser([]byte(`{"telegram": {}}`), "300000000000000002", DiscordUser{ID: 42, Role: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	var c Config
	if err := json.Unmarshal(out, &c); err != nil || c.Discord.Users["300000000000000002"].ID != 42 {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestSetDiscordUserRefusesBadInput(t *testing.T) {
	if _, err := SetDiscordUser([]byte(`{}`), "42", DiscordUser{}); err == nil {
		t.Fatal("a Telegram-sized id is not a Discord id")
	}
	if _, err := SetDiscordUser([]byte(`{}`), "300000000000000002", DiscordUser{Role: "admin"}); err == nil {
		t.Fatal("unknown role")
	}
	if _, err := SetDiscordUser([]byte(`[1]`), "300000000000000002", DiscordUser{}); err == nil {
		t.Fatal("not an object")
	}
}
