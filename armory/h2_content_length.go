package armory

import (
	"fmt"
	"strconv"
	"strings"
	"text/template"
	"text/template/parse"

	"github.com/tfkr-ae/marasi/rawhttp"
)

// h2ContentLengthFunction marks a template's own HTTP/2 content-length value
// after parsing so each render knows where that value landed. It is added to
// the template's FuncMap only after Parse, so template text cannot call it.
const h2ContentLengthFunction = "h2ContentLength"

// clSpan records the byte range of the template's own HTTP/2 content-length
// value in one rendered request.
type clSpan struct {
	start, end int
	marks      int
}

// markH2ContentLength records where value is about to be written into
// ctx.output and returns value unchanged.
func markH2ContentLength(ctx templateCtx, value string) string {
	if ctx.output != nil && ctx.cl != nil {
		ctx.cl.start = ctx.output.Len()
		ctx.cl.end = ctx.cl.start + len(value)
		ctx.cl.marks++
	}
	return value
}

// h2HeadInfo describes the head and body of raw when read as HTTP/2 text
// (h2engine_text.go: readH2RequestText).
type h2HeadInfo struct {
	bodyLen     int
	clCount     int
	hasTE       bool
	clValStart  int
	clValEnd    int
	clLineStart int
	clValue     string
}

// parseH2Head reads raw's request line, field lines and body the same way
// readH2RequestText does, reporting false when raw is not valid HTTP/2 text.
func parseH2Head(raw string) (h2HeadInfo, bool) {
	head, _, body := splitHead(raw)
	if !rawhttp.IsHTTP2Text(head) {
		return h2HeadInfo{}, false
	}
	firstNL := strings.IndexByte(head, '\n')
	reqLine := head
	if firstNL >= 0 {
		reqLine = head[:firstNL]
	}
	reqLine = strings.TrimSuffix(reqLine, "\r")
	_, after, ok := strings.Cut(reqLine, " ")
	lastSpace := strings.LastIndex(after, " ")
	if !ok || lastSpace < 0 || after[lastSpace+1:] != "HTTP/2" {
		return h2HeadInfo{}, false
	}

	info := h2HeadInfo{bodyLen: len(body)}
	if firstNL < 0 {
		return info, true
	}

	for pos := firstNL + 1; pos <= len(head); {
		relNL := strings.IndexByte(head[pos:], '\n')
		var lineEnd, nextPos int
		if relNL < 0 {
			lineEnd = len(head)
			nextPos = len(head) + 1
		} else {
			lineEnd = pos + relNL
			nextPos = lineEnd + 1
		}
		rawLine := head[pos:lineEnd]
		contentEnd := lineEnd
		if strings.HasSuffix(rawLine, "\r") {
			rawLine = rawLine[:len(rawLine)-1]
			contentEnd--
		}
		if rawLine != "" {
			colon := strings.IndexByte(rawLine[1:], ':') + 1
			if colon <= 0 {
				return h2HeadInfo{}, false
			}
			name := rawLine[:colon]
			valStart := pos + colon + 1
			if valStart < contentEnd && head[valStart] == ' ' {
				valStart++
			}
			switch {
			case strings.EqualFold(name, "transfer-encoding"):
				info.hasTE = true
			case strings.EqualFold(name, "content-length"):
				info.clCount++
				if info.clCount == 1 {
					info.clValStart = valStart
					info.clValEnd = contentEnd
					info.clLineStart = pos
					info.clValue = head[valStart:contentEnd]
				}
			}
		}
		pos = nextPos
	}
	return info, true
}

// prepareH2ContentLength enables in-place HTTP/2 content-length updates on
// tmpl when its fallback render has a single content-length equal to its body
// length, no transfer-encoding, and no template action on that line
// (docs/adr/2026-11-19-marasi-owns-its-http2-framing.md). Any other template
// is left untouched so HTTP/2 desync inputs go out as typed.
func prepareH2ContentLength(tmpl *armoryTemplate) {
	if tmpl.template == nil || tmpl.template.Tree == nil || tmpl.template.Tree.Root == nil {
		return
	}
	fallback, _, err := tmpl.execute(nil)
	if err != nil {
		return
	}
	info, ok := parseH2Head(fallback)
	if !ok || info.hasTE || info.clCount != 1 {
		return
	}
	if info.clValue != strconv.Itoa(info.bodyLen) {
		return
	}

	// Requiring the preceding newline and trailing newline (or EOF) to sit in
	// one top-level TextNode guarantees no payload position or action lies
	// inside, abuts, or generates the content-length line.
	lineStart := info.clLineStart - 1
	if lineStart < 0 || fallback[lineStart] != '\n' {
		return
	}
	lineEnd, atEOF := h2LineBoundsEnd(fallback, info.clValEnd)
	needle := fallback[lineStart:lineEnd]
	valRelStart := info.clValStart - lineStart
	valRelEnd := info.clValEnd - lineStart

	root := tmpl.template.Tree.Root
	origNodes := root.Nodes
	markerFuncs := template.FuncMap{
		h2ContentLengthFunction: markH2ContentLength,
	}
	actionTrees, err := parse.Parse(h2ContentLengthFunction, fmt.Sprintf("{{%s $ %q}}", h2ContentLengthFunction, info.clValue), "", "", markerFuncs)
	if err != nil {
		return
	}
	marker := actionTrees[h2ContentLengthFunction].Root.Nodes[0]

	for nodeIdx, node := range origNodes {
		textNode, ok := node.(*parse.TextNode)
		if !ok {
			continue
		}
		text := string(textNode.Text)
		for searchFrom := 0; searchFrom < len(text); {
			rel := strings.Index(text[searchFrom:], needle)
			if rel < 0 {
				break
			}
			matchStart := searchFrom + rel
			matchEnd := matchStart + len(needle)
			searchFrom = matchStart + 1
			if atEOF && (matchEnd != len(text) || nodeIdx != len(origNodes)-1) {
				continue
			}

			valStartInNode := matchStart + valRelStart
			valEndInNode := matchStart + valRelEnd
			replacement := make([]parse.Node, 0, len(origNodes)+2)
			replacement = append(replacement, origNodes[:nodeIdx]...)
			if valStartInNode > 0 {
				replacement = append(replacement, &parse.TextNode{
					NodeType: parse.NodeText,
					Text:     textNode.Text[:valStartInNode],
				})
			}
			replacement = append(replacement, marker)
			if valEndInNode < len(textNode.Text) {
				replacement = append(replacement, &parse.TextNode{
					NodeType: parse.NodeText,
					Text:     textNode.Text[valEndInNode:],
				})
			}
			replacement = append(replacement, origNodes[nodeIdx+1:]...)

			root.Nodes = replacement
			tmpl.template.Funcs(markerFuncs)
			checkRaw, cl, err := tmpl.execute(nil)
			if err == nil && cl.marks == 1 && cl.start == info.clValStart && cl.end == info.clValEnd && len(checkRaw) == len(fallback) {
				tmpl.trackH2ContentLength = true
				return
			}
			root.Nodes = origNodes
		}
	}
}

// h2LineBoundsEnd returns the end offset of the content-length line including
// its line ending, and whether the line ends at EOF with no trailing newline.
func h2LineBoundsEnd(raw string, valEnd int) (int, bool) {
	switch {
	case strings.HasPrefix(raw[valEnd:], "\r\n"):
		return valEnd + 2, false
	case strings.HasPrefix(raw[valEnd:], "\n"):
		return valEnd + 1, false
	default:
		return len(raw), true
	}
}

// adjustH2ContentLength updates raw's template-owned content-length value in
// place to the rendered body's byte length, leaving raw untouched if a payload
// added another content-length, added transfer-encoding, pushed the template's
// content-length past the head with a blank line, or broke the HTTP/2 head.
func adjustH2ContentLength(raw string, cl clSpan) string {
	if cl.marks != 1 {
		return raw
	}
	info, ok := parseH2Head(raw)
	if !ok || info.hasTE || info.clCount != 1 {
		return raw
	}
	if info.clValStart != cl.start || info.clValEnd != cl.end {
		return raw
	}
	bodyLen := strconv.Itoa(info.bodyLen)
	if info.clValue == bodyLen {
		return raw
	}
	return raw[:cl.start] + bodyLen + raw[cl.end:]
}
