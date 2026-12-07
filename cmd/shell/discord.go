package main

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/rcliao/shell/internal/config"
	"github.com/spf13/cobra"
)

func newDiscordCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "discord",
		Short: "Manage the Discord integration",
	}
	cmd.AddCommand(newDiscordLinkCmd())
	return cmd
}

// shell discord link: one command instead of the same hand edit in every
// agent's config. Every agent must know the same people, or one of them
// ignores a person the other answers.
func newDiscordLinkCmd() *cobra.Command {
	var (
		id     int64
		label  string
		role   string
		agents []string
		dryRun bool
	)
	cmd := &cobra.Command{
		Use:   "link <discord-user-id>",
		Short: "Link a Discord person in every agent's config",
		Long: `Link a Discord person so the agents answer them.

Writes discord.users in each agent's config.json (all agents under
~/.shell/agents unless --agent is given), keeping a backup beside it.
Linking an id again changes only the flags given. Restart the agents to apply:

  shell multi restart

Roles: an owner may do everything; a member may chat, steer, stop and
regenerate, but not run /new or the operator commands.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !config.ValidDiscordRole(role) {
				return fmt.Errorf("unknown role %q (want owner or member)", role)
			}
			if len(agents) == 0 {
				found, err := discoverAgents()
				if err != nil {
					return err
				}
				agents = found
			}
			if len(agents) == 0 {
				return fmt.Errorf("no agents found")
			}
			// Work out every file before writing any, so a config that
			// cannot be edited stops the run before anything changes. A
			// write that fails midway leaves earlier agents changed; each
			// has its backup.
			type edit struct {
				path string
				old  []byte
				new  []byte
			}
			var edits []edit
			for _, name := range agents {
				path := agentConfigPath(name)
				old, err := os.ReadFile(path)
				if err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
				// Linking a person again changes only what was asked for:
				// without this, relinking an owner to fix a label would
				// make them a member and drop their Telegram id.
				user := config.DiscordUser{ID: id, Label: label, Role: role}
				var cur struct {
					Discord config.DiscordConfig `json:"discord"`
				}
				if err := json.Unmarshal(old, &cur); err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
				if prev, ok := cur.Discord.Users[args[0]]; ok && prev.Valid() {
					if !cmd.Flags().Changed("id") {
						user.ID = prev.ID
					}
					if !cmd.Flags().Changed("label") {
						user.Label = prev.Label
					}
					if !cmd.Flags().Changed("role") {
						user.Role = prev.EffectiveRole()
					}
				}
				updated, err := config.SetDiscordUser(old, args[0], user)
				if err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
				edits = append(edits, edit{path, old, updated})
			}
			stamp := time.Now().Format("20060102-150405")
			for i, e := range edits {
				if dryRun {
					fmt.Fprintf(cmd.OutOrStdout(), "  %s: would link %s\n", agents[i], args[0])
					continue
				}
				info, err := os.Stat(e.path)
				if err != nil {
					return err
				}
				backup := e.path + ".bak-" + stamp
				if err := os.WriteFile(backup, e.old, info.Mode().Perm()); err != nil {
					return fmt.Errorf("%s: backup: %w", agents[i], err)
				}
				tmp := e.path + ".tmp"
				if err := os.WriteFile(tmp, e.new, info.Mode().Perm()); err != nil {
					return fmt.Errorf("%s: %w", agents[i], err)
				}
				if err := os.Rename(tmp, e.path); err != nil {
					return fmt.Errorf("%s: %w", agents[i], err)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "  %s: linked %s (backup %s)\n", agents[i], args[0], backup)
			}
			if !dryRun {
				fmt.Fprintln(cmd.OutOrStdout(), "Restart to apply: shell multi restart")
			}
			return nil
		},
	}
	cmd.Flags().Int64Var(&id, "id", 0, "the person's Telegram user id, if they have one (keeps their label, memory and allowlist entry)")
	cmd.Flags().StringVar(&label, "label", "", "the name the agents call this person")
	cmd.Flags().StringVar(&role, "role", config.DiscordRoleMember, "owner or member")
	cmd.Flags().StringSliceVar(&agents, "agent", nil, "agent to update (repeatable; default: all)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "show what would change without writing")
	return cmd
}
