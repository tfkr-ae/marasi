package main

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/skills"
)

var skillVersion bool

func init() {
	skillCmd.Long = `Print the agent skill file that matches this version of marasi, or one of
its references.

The skill teaches a coding agent to drive Marasi through this CLI. Save it
where your agent loads skills, for example:

  marasi skill > ~/.agents/skills/marasi/SKILL.md

The skill names its version. --version prints the version this marasi ships,
so an agent can tell when its saved copy is out of date.

A reference covers one area in depth, and the skill says when to read it:

  marasi skill TOPIC

Topics: ` + strings.Join(skills.Topics, ", ")
	skillCmd.ValidArgs = skills.Topics
	skillCmd.Flags().BoolVar(&skillVersion, "version", false, "Print only the skill's version")
	rootCmd.AddCommand(skillCmd)
}

var skillCmd = &cobra.Command{
	Use:   "skill [TOPIC]",
	Short: "Print the agent skill file for this version",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if jsonOutput {
			return errors.New("skill does not support --json")
		}
		if skillVersion {
			if len(args) > 0 {
				return errors.New("--version takes no topic")
			}
			_, err := fmt.Fprintln(cmd.OutOrStdout(), skills.Version)
			return err
		}
		text := skills.Marasi
		if len(args) == 1 {
			reference, ok := skills.Reference(args[0])
			if !ok {
				return fmt.Errorf("unknown skill topic %q: choose one of %s", args[0], strings.Join(skills.Topics, ", "))
			}
			text = reference
		}
		_, err := io.WriteString(cmd.OutOrStdout(), text)
		return err
	},
}
