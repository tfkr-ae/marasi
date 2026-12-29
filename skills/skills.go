// Package skills holds the text that teaches agents to use Marasi: the skill
// for the CLI, and the guide and server instructions for the MCP server.
//
// Text that both need lives in the skill files, between a line
// <!-- shared: NAME --> and a line <!-- /shared -->. A guide file includes it
// with the first line alone. The lines themselves are never printed. Shared
// text names no CLI command and no tool.
package skills

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
)

// versionPlaceholder marks where the skill file names its own version. It is
// replaced when the skill is printed, so the version can be a hash of the
// files without the files having to contain their own hash.
const versionPlaceholder = "SKILL_VERSION"

//go:embed marasi guide
var files embed.FS

// skillFiles are the printed skill files by path, and shared the text of
// their shared sections by name.
var skillFiles, shared = readSkill()

// Version identifies this build's skill text: the first 12 hex digits of a
// SHA-256 over the skill file and every reference, in name order. It changes
// exactly when any of them changes, so an agent holding a saved copy can tell
// that the installed marasi ships a different one.
var Version = version()

// Marasi is the agent skill file for the marasi CLI, with its version filled
// in.
var Marasi = strings.ReplaceAll(skillFiles["marasi/SKILL.md"], versionPlaceholder, Version)

// Topics lists the references `marasi skill TOPIC` prints, in name order.
var Topics = topics()

// Reference returns the reference for topic, and false when there is none.
func Reference(topic string) (string, bool) {
	text, ok := skillFiles[referencePath(topic)]
	return text, ok
}

// ServerInstructions is what the MCP server tells every agent that connects.
// Claude Code cuts it at 4,096 characters.
var ServerInstructions = guideFile("instructions")

// GuideTopic is one topic of the MCP server's guide.
type GuideTopic struct {
	Name string
	// ReadBefore says when an agent needs the topic.
	ReadBefore string
}

// GuideTopics lists the guide's topics.
var GuideTopics = []GuideTopic{
	{"traffic", "capture traffic, or write a traffic query beyond a simple host, path or status match"},
	{"assessment", "record a test case, a finding or its evidence"},
	{"launching", "launch a request, replay a pair, or edit a request held in Checkpoint"},
	{"streams", "read, hold, edit, inject into or replay a gRPC, gRPC-Web or Connect call, a server-sent event stream or NDJSON, or add a protobuf schema"},
	{"armory", "create an Armory template or run, or fuzz a gRPC call"},
	{"remote", "work with an instance on another machine, open or change its network address or control password, or pair a device"},
	{"rigs", "write, install, update or approve a rig, change its settings or run its actions"},
	{"workshop", "run a Lua script, or attach a Bench hook to live traffic"},
}

// Guide returns the text of a guide topic, and false when there is none.
func Guide(topic string) (string, bool) {
	if !slices.ContainsFunc(GuideTopics, func(known GuideTopic) bool { return known.Name == topic }) {
		return "", false
	}
	return guideFile(topic), true
}

// The lines that mark a shared section.
const (
	sharedStart = "<!-- shared: "
	sharedName  = " -->"
	sharedEnd   = "<!-- /shared -->"
)

// readSkill reads the skill files, takes out the lines that mark shared
// sections, and returns the sections' text by name.
func readSkill() (printed, sections map[string]string) {
	printed, sections = map[string]string{}, map[string]string{}
	err := fs.WalkDir(files, "marasi", func(file string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		var page, section strings.Builder
		name := ""
		for line := range strings.Lines(readFile(file)) {
			started, starts := sharedSection(line)
			switch {
			case starts:
				if _, taken := sections[started]; taken || name != "" {
					return fmt.Errorf("%s: shared section %s starts inside another or is there twice", file, started)
				}
				name = started
			case strings.TrimSpace(line) == sharedEnd:
				if name == "" {
					return fmt.Errorf("%s: a shared section ends that never started", file)
				}
				sections[name], name = section.String(), ""
				section.Reset()
			default:
				page.WriteString(line)
				if name != "" {
					section.WriteString(line)
				}
			}
		}
		if name != "" {
			return fmt.Errorf("%s: shared section %s never ends", file, name)
		}
		printed[file] = page.String()
		return nil
	})
	if err != nil {
		panic(err)
	}
	return printed, sections
}

// guideFile returns a guide file with its shared sections filled in.
func guideFile(name string) string {
	var text strings.Builder
	for line := range strings.Lines(readFile("guide/" + name + ".md")) {
		if section, ok := sharedSection(line); ok {
			included, ok := shared[section]
			if !ok {
				panic(fmt.Sprintf("guide/%s.md: the skill has no shared section %s", name, section))
			}
			line = included
		}
		text.WriteString(line)
	}
	return text.String()
}

// sharedSection returns the section that line starts or includes.
func sharedSection(line string) (string, bool) {
	name, ok := strings.CutPrefix(strings.TrimSpace(line), sharedStart)
	if !ok {
		return "", false
	}
	return strings.CutSuffix(name, sharedName)
}

func readFile(name string) string {
	text, err := files.ReadFile(name)
	if err != nil {
		panic(err)
	}
	return string(text)
}

func referencePath(topic string) string { return "marasi/references/" + topic + ".md" }

func topics() []string {
	var names []string
	for file := range skillFiles {
		if path.Dir(file) == "marasi/references" {
			names = append(names, strings.TrimSuffix(path.Base(file), ".md"))
		}
	}
	slices.Sort(names)
	return names
}

func version() string {
	hash := sha256.New()
	hash.Write([]byte(skillFiles["marasi/SKILL.md"]))
	for _, topic := range topics() {
		hash.Write([]byte{0})
		hash.Write([]byte(topic))
		hash.Write([]byte{0})
		hash.Write([]byte(skillFiles[referencePath(topic)]))
	}
	return hex.EncodeToString(hash.Sum(nil))[:12]
}
