package armory

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"text/template/parse"

	"github.com/tfkr-ae/marasi/domain"
)

// ErrTemplateFailed means a run's template stopped rendering part way through
// its payloads. A run ends there too.
var ErrTemplateFailed = errors.New("armory template failed to render")

// headTemplate renders the heads of a template's requests without their
// bodies.
type headTemplate struct {
	template *armoryTemplate
	// positions are the payload positions that can change the request's
	// scheme, host, port or path, in order. The others change only the body,
	// the query string or a header that does not name the origin.
	positions []int
}

// ForEachHead calls visit with the head of the requests run sends, in the
// order it sends them, and stops at the first error. It sends nothing. Heads
// that differ only where the scheme, host, port and path cannot be affected
// are given once, so a run whose payloads all sit in the body gives one head
// and reads no wordlist. A head may be followed by body text.
//
// A template function that gives a new value on each call, uuid, gives visit
// other values than the run will send.
//
// An error is visit's own, ctx's, one wrapping ErrTemplateFailed, or one from
// reading a wordlist.
func (manager *Manager) ForEachHead(ctx context.Context, run *domain.ArmoryRun, visit func(head string) error) error {
	if run == nil {
		return errors.New("armory run is required")
	}
	tmpl, err := manager.parseTemplate(run.TemplateSnapshot, run.TemplateFraming)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrTemplateFailed, err)
	}
	if err := validateWordlists(run, tmpl); err != nil {
		return err
	}
	heads, err := headTemplateOf(tmpl)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrTemplateFailed, err)
	}
	use := func(payloads map[int]string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		head, _, err := heads.template.execute(payloads)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrTemplateFailed, err)
		}
		return visit(head)
	}

	positions, wordlists := heads.positions, run.Wordlists
	if len(positions) == 0 {
		return use(nil)
	}
	switch run.AttackType {
	case domain.ArmoryAttackHarpoon:
		// While the run works through the other positions, these keep
		// their fallback.
		if len(positions) < tmpl.positionCount {
			if err := use(nil); err != nil {
				return err
			}
		}
		if len(run.Wordlists) > 1 {
			wordlists = make([]string, len(positions))
			for index, position := range positions {
				wordlists[index] = run.Wordlists[position]
			}
		}
	case domain.ArmoryAttackTandem:
		// The shortest wordlist ends the run, whichever position it is for.
		positions = tmpl.allPositions()
	case domain.ArmoryAttackMaelstrom:
		wordlists = make([]string, len(positions))
		for index, position := range positions {
			wordlists[index] = run.Wordlists[position]
		}
	}
	return manager.forEachPayloads(ctx, run.AttackType, positions, wordlists, use)
}

// headTemplateOf cuts tmpl after the blank line that ends its head, and finds
// the positions that can change the request's URL. It is conservative: where
// the template's text does not settle what a position can change, the
// position counts, and a head holding control flow or variables is rendered
// with the whole template and every position.
func headTemplateOf(tmpl *armoryTemplate) (*headTemplate, error) {
	whole := &headTemplate{template: tmpl, positions: tmpl.allPositions()}
	if tmpl.template.Tree == nil || tmpl.template.Root == nil {
		return whole, nil
	}
	tree := tmpl.template.Copy()
	scan := headScan{first: true, positions: make(payloadPositions)}
	for index, node := range tree.Root.Nodes {
		switch node := node.(type) {
		case *parse.TextNode:
			end := scan.text(string(node.Text))
			if end < 0 {
				continue
			}
			node.Text = node.Text[:end]
			tree.Root.Nodes = tree.Root.Nodes[:index+1]
			head, err := tmpl.template.Clone()
			if err != nil {
				return nil, fmt.Errorf("copying armory template: %w", err)
			}
			if head, err = head.AddParseTree("head", tree); err != nil {
				return nil, fmt.Errorf("copying armory template: %w", err)
			}
			positions := make([]int, 0, len(scan.positions))
			for position := range scan.positions {
				positions = append(positions, position)
			}
			slices.Sort(positions)
			return &headTemplate{template: &armoryTemplate{template: head}, positions: positions}, nil
		case *parse.ActionNode:
			if len(node.Pipe.Decl) > 0 || !scan.started() {
				return whole, nil
			}
			if err := scan.action(node); err != nil {
				return nil, err
			}
		default:
			return whole, nil
		}
	}
	// No blank line in the text: an action may hold it, or there is no body.
	return whole, nil
}

// headScan reads a template's head line by line.
type headScan struct {
	// first is set while line is the request line.
	first bool
	// line is the literal text of the line so far, without its actions.
	line string
	// previousCR is set when the line before ended with CRLF.
	previousCR bool
	// acted is set once the line holds an action, and broken once an action
	// on it might have printed a line end, so that the text after it could
	// be any line. safe is set while an action on the line cannot change the
	// URL; a header line settles it at its first action, by the text before.
	acted, broken, safe bool
	// positions are the positions found so far that can change the URL.
	positions payloadPositions
}

// started reports whether the request line has begun, with text. Before
// that, an action could print the request line itself.
func (scan *headScan) started() bool {
	return !scan.first || strings.Trim(scan.line, "\r") != ""
}

// text reads literal text and returns the offset after the blank line that
// ends the head, or -1. A bare LF followed by CRLF ends an HTTP/1.1 head but
// not an HTTP/2 one, and is read past.
func (scan *headScan) text(text string) int {
	for offset := 0; ; {
		length := strings.IndexByte(text[offset:], '\n')
		if length < 0 {
			scan.line += text[offset:]
			return -1
		}
		scan.line += text[offset : offset+length]
		offset += length + 1
		blank := !scan.acted && (scan.line == "" || scan.line == "\r")
		if scan.first && blank {
			// Blank lines before the request line are skipped.
			scan.line = ""
			continue
		}
		if blank && (scan.line == "" || scan.previousCR) {
			return offset
		}
		scan.previousCR = strings.HasSuffix(scan.line, "\r")
		scan.first, scan.line, scan.acted, scan.broken, scan.safe = false, "", false, false, false
	}
}

// action reads an action and keeps the positions it declares if they can
// change the URL.
func (scan *headScan) action(node *parse.ActionNode) error {
	switch {
	case scan.first:
		// The query string begins at the first "?" of the target and ends
		// at the next space.
		_, target, _ := strings.Cut(scan.line, " ")
		_, query, found := strings.Cut(target, "?")
		scan.safe = found && !strings.Contains(query, " ")
	case !scan.acted:
		scan.safe = !namesOrigin(scan.line)
	}
	scan.acted = true
	scan.broken = scan.broken || !staysInline(node.Pipe)
	if scan.safe && !scan.broken {
		return nil
	}
	return walkTemplateNode(node, scan.positions)
}

// namesOrigin reports whether a header line that starts with prefix can name
// where the request goes: Host, a pseudo-header field, a line whose name is
// not all in prefix, or one that continues the line before.
func namesOrigin(prefix string) bool {
	name, _, found := strings.Cut(prefix, ":")
	return !found || name == "" || name[0] == ' ' || name[0] == '\t' || strings.EqualFold(strings.TrimSpace(name), "host")
}

// inlineFunctions are the template functions that never print a line end
// their input does not have.
var inlineFunctions = map[string]bool{
	"upper": true, "lower": true, "reverse": true, "trim": true, "base64": true, "hex": true, "sha256": true,
	"urlencode": true, "pathescape": true, rawFunction: true,
}

// staysInline reports whether pipe is sure to print no line end: it is a
// payload position as the @@ markers write it, uuid, or a constant. A payload
// is one line of a wordlist, so it holds none.
func staysInline(pipe *parse.PipeNode) bool {
	for index, command := range pipe.Cmds {
		if index > 0 {
			name, ok := command.Args[0].(*parse.IdentifierNode)
			if !ok || len(command.Args) != 1 || !inlineFunctions[name.Ident] {
				return false
			}
			continue
		}
		switch first := command.Args[0].(type) {
		case *parse.FieldNode:
			if len(command.Args) != 3 {
				return false
			}
			fallback, ok := command.Args[2].(*parse.StringNode)
			if !ok || strings.Contains(fallback.Text, "\n") {
				return false
			}
		case *parse.IdentifierNode:
			if first.Ident != "uuid" || len(command.Args) != 1 {
				return false
			}
		case *parse.StringNode:
			if strings.Contains(first.Text, "\n") {
				return false
			}
		default:
			return false
		}
	}
	return true
}
