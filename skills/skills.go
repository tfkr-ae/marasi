// Package skills holds the agent skill files shipped with Marasi.
package skills

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"path"
	"slices"
	"strings"
)

// versionPlaceholder marks where the skill file names its own version. It is
// replaced when the skill is printed, so the version can be a hash of the
// files without the files having to contain their own hash.
const versionPlaceholder = "SKILL_VERSION"

//go:embed marasi/SKILL.md
var marasiTemplate string

//go:embed marasi/references/*.md
var references embed.FS

// Version identifies this build's skill text: the first 12 hex digits of a
// SHA-256 over the skill file and every reference, in name order. It changes
// exactly when any of them changes, so an agent holding a saved copy can tell
// that the installed marasi ships a different one.
var Version = version()

// Marasi is the agent skill file for the marasi CLI, with its version filled
// in.
var Marasi = strings.ReplaceAll(marasiTemplate, versionPlaceholder, Version)

// Topics lists the references `marasi skill TOPIC` prints, in name order.
var Topics = topics()

// Reference returns the reference for topic, and false when there is none.
func Reference(topic string) (string, bool) {
	if !slices.Contains(Topics, topic) {
		return "", false
	}
	text, err := fs.ReadFile(references, "marasi/references/"+topic+".md")
	if err != nil {
		return "", false
	}
	return string(text), true
}

func topics() []string {
	entries, err := fs.ReadDir(references, "marasi/references")
	if err != nil {
		panic(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, strings.TrimSuffix(entry.Name(), path.Ext(entry.Name())))
	}
	slices.Sort(names)
	return names
}

func version() string {
	hash := sha256.New()
	hash.Write([]byte(marasiTemplate))
	for _, topic := range topics() {
		text, err := fs.ReadFile(references, "marasi/references/"+topic+".md")
		if err != nil {
			panic(err)
		}
		hash.Write([]byte{0})
		hash.Write([]byte(topic))
		hash.Write([]byte{0})
		hash.Write(text)
	}
	return hex.EncodeToString(hash.Sum(nil))[:12]
}
