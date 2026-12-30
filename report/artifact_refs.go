package report

import (
	"encoding/base64"
	"strings"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// resolveMarkdownArtifacts replaces record-scoped Markdown artifact:<id>
// image and link references in markdown. Only artifacts present in allowed are
// resolved; foreign or missing IDs degrade to safe fallback text without
// failing report export. Fenced code blocks and inline backtick code spans are
// preserved untouched.
func (g *Generator) resolveMarkdownArtifacts(markdown string, allowed []*domain.ArtifactMetadata) string {
	if !strings.Contains(strings.ToLower(markdown), "artifact:") {
		return markdown
	}
	byID := make(map[uuid.UUID]*domain.ArtifactMetadata, len(allowed))
	for _, meta := range allowed {
		if meta != nil {
			byID[meta.ID] = meta
		}
	}
	dataURIs := make(map[uuid.UUID]string)

	var out strings.Builder
	out.Grow(len(markdown))

	n := len(markdown)
	i := 0
	atLineStart := true
	var fenceChar byte
	fenceLen := 0

	for i < n {
		if atLineStart {
			lineEnd := strings.IndexByte(markdown[i:], '\n')
			if lineEnd < 0 {
				lineEnd = n
			} else {
				lineEnd += i + 1
			}
			line := markdown[i:lineEnd]
			if fenceLen > 0 {
				out.WriteString(line)
				if isClosingFence(line, fenceChar, fenceLen) {
					fenceChar = 0
					fenceLen = 0
				}
				i = lineEnd
				atLineStart = true
				continue
			}
			if ch, length := openingFence(line); length >= 3 {
				fenceChar = ch
				fenceLen = length
				out.WriteString(line)
				i = lineEnd
				atLineStart = true
				continue
			}
		}

		// Preserve inline code spans verbatim.
		if markdown[i] == '`' {
			ticks := 0
			for i+ticks < n && markdown[i+ticks] == '`' {
				ticks++
			}
			if closeIdx := findClosingBackticks(markdown, i+ticks, ticks); closeIdx >= 0 {
				spanEnd := closeIdx + ticks
				out.WriteString(markdown[i:spanEnd])
				atLineStart = strings.HasSuffix(markdown[i:spanEnd], "\n")
				i = spanEnd
				continue
			}
			out.WriteString(markdown[i : i+ticks])
			atLineStart = false
			i += ticks
			continue
		}

		// Parse ![alt](dest) or [label](dest).
		if markdown[i] == '!' && i+1 < n && markdown[i+1] == '[' {
			if replacement, nextIdx, ok := g.tryResolveArtifactRef(markdown, i, true, byID, dataURIs); ok {
				out.WriteString(replacement)
				atLineStart = strings.HasSuffix(replacement, "\n")
				i = nextIdx
				continue
			}
		} else if markdown[i] == '[' {
			if replacement, nextIdx, ok := g.tryResolveArtifactRef(markdown, i, false, byID, dataURIs); ok {
				out.WriteString(replacement)
				atLineStart = strings.HasSuffix(replacement, "\n")
				i = nextIdx
				continue
			}
		}

		ch := markdown[i]
		out.WriteByte(ch)
		atLineStart = ch == '\n'
		i++
	}

	return out.String()
}

func (g *Generator) tryResolveArtifactRef(
	markdown string,
	start int,
	isImage bool,
	byID map[uuid.UUID]*domain.ArtifactMetadata,
	dataURIs map[uuid.UUID]string,
) (string, int, bool) {
	labelStart := start + 1
	if isImage {
		labelStart = start + 2
	}
	labelEnd := findClosingBracket(markdown, labelStart)
	if labelEnd < 0 || labelEnd+1 >= len(markdown) || markdown[labelEnd+1] != '(' {
		return "", 0, false
	}
	destStart := labelEnd + 2
	destEnd := findClosingParen(markdown, destStart)
	if destEnd < 0 {
		return "", 0, false
	}

	label := markdown[labelStart:labelEnd]
	rawDest := strings.TrimSpace(markdown[destStart:destEnd])
	uri, title := splitDestinationAndTitle(rawDest)
	if len(uri) < len("artifact:") || !strings.EqualFold(uri[:len("artifact:")], "artifact:") {
		return "", 0, false
	}

	idText := strings.TrimSpace(uri[len("artifact:"):])
	id, err := uuid.Parse(idText)
	meta, allowed := byID[id]
	if err != nil || !allowed {
		return missingArtifactFallback(label), destEnd + 1, true
	}

	if strings.HasPrefix(strings.ToLower(meta.MimeType), "image/") {
		dataURI, cached := dataURIs[meta.ID]
		if !cached {
			if g.repo == nil {
				return missingArtifactFallback(firstNonEmpty(label, meta.Filename)), destEnd + 1, true
			}
			artifact, err := g.repo.GetArtifact(meta.ID)
			if err != nil {
				return missingArtifactFallback(firstNonEmpty(label, meta.Filename)), destEnd + 1, true
			}
			dataURI = "data:" + meta.MimeType + ";base64," + base64.StdEncoding.EncodeToString(artifact.Data)
			dataURIs[meta.ID] = dataURI
		}
		prefix := "["
		if isImage {
			prefix = "!["
		}
		if title != "" {
			return prefix + label + "](" + dataURI + " " + title + ")", destEnd + 1, true
		}
		return prefix + label + "](" + dataURI + ")", destEnd + 1, true
	}

	safeFilename := sanitizeInlineText(meta.Filename)
	safeLabel := sanitizeInlineText(label)
	if safeLabel != "" && safeLabel != safeFilename {
		return safeLabel + " (" + safeFilename + ")", destEnd + 1, true
	}
	return safeFilename, destEnd + 1, true
}

func missingArtifactFallback(label string) string {
	clean := sanitizeInlineText(label)
	if clean != "" {
		return "[Missing artifact: " + clean + "]"
	}
	return "[Missing artifact]"
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func sanitizeInlineText(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		switch r {
		case '\r', '\n', '\t':
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

func openingFence(line string) (byte, int) {
	trimmed := strings.TrimRight(line, "\r\n")
	spaces := 0
	for spaces < len(trimmed) && spaces < 3 && trimmed[spaces] == ' ' {
		spaces++
	}
	rest := trimmed[spaces:]
	if len(rest) < 3 || (rest[0] != '`' && rest[0] != '~') {
		return 0, 0
	}
	ch := rest[0]
	count := 0
	for count < len(rest) && rest[count] == ch {
		count++
	}
	if ch == '`' && strings.ContainsRune(rest[count:], '`') {
		return 0, 0
	}
	return ch, count
}

func isClosingFence(line string, fenceChar byte, fenceLen int) bool {
	trimmed := strings.TrimRight(line, "\r\n")
	spaces := 0
	for spaces < len(trimmed) && spaces < 3 && trimmed[spaces] == ' ' {
		spaces++
	}
	rest := trimmed[spaces:]
	count := 0
	for count < len(rest) && rest[count] == fenceChar {
		count++
	}
	if count < fenceLen {
		return false
	}
	return strings.TrimSpace(rest[count:]) == ""
}

func findClosingBackticks(s string, start, count int) int {
	n := len(s)
	for i := start; i < n; {
		if s[i] != '`' {
			i++
			continue
		}
		run := 0
		for i+run < n && s[i+run] == '`' {
			run++
		}
		if run == count {
			return i
		}
		i += run
	}
	return -1
}

func findClosingBracket(s string, start int) int {
	depth := 1
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return i
			}
		case '\n':
			return -1
		}
	}
	return -1
}

func findClosingParen(s string, start int) int {
	depth := 1
	var quote byte
	for i := start; i < len(s); i++ {
		ch := s[i]
		if ch == '\\' {
			i++
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '"', '\'':
			quote = ch
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		case '\n':
			return -1
		}
	}
	return -1
}

func splitDestinationAndTitle(raw string) (string, string) {
	if raw == "" {
		return "", ""
	}
	if raw[0] == '<' {
		if end := strings.IndexByte(raw, '>'); end > 0 {
			return strings.TrimSpace(raw[1:end]), strings.TrimSpace(raw[end+1:])
		}
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] == ' ' || raw[i] == '\t' {
			return raw[:i], strings.TrimSpace(raw[i:])
		}
	}
	return raw, ""
}
