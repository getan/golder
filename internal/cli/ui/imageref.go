// This file implements the local-image input syntax for prompts (US-010/#126).
// A prompt may reference local image files with either `@image:<path>` or the
// Markdown image form `![alt](<path>)`. Each reference is read from disk,
// base64-encoded, and attached to the user message as an agentcore.ImageContent
// block so a multimodal model can see it. The remaining (non-reference) text is
// kept as a TextContent block. References that cannot be read are reported as an
// error rather than silently dropped, so the user knows the image was not sent.
package ui

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/getan/golder/internal/agentcore"
)

// imageRefPattern matches the two supported image-reference syntaxes:
//   - @image:<path>              (path runs to the next whitespace)
//   - ![alt](<path>)             (Markdown image; alt text is ignored)
//
// The path in the Markdown form may contain spaces; the @image form may not
// (whitespace terminates it), matching the convention that @image is a bare
// token while the Markdown form is explicitly delimited by parentheses.
var imageRefPattern = regexp.MustCompile(`!\[[^\]]*\]\(([^)]+)\)|@image:(\S+)`)

// HasImageReferences reports whether submitting the text would read a local
// image. A remote text-only frontend must reject these instead of reading a path
// selected by a paired client outside the normal tool permission gates.
func HasImageReferences(prompt string) bool { return imageRefPattern.MatchString(prompt) }

// BuildUserContent turns a raw prompt line into a content list. When the prompt
// contains no image references it returns a single TextContent (the common
// case). Otherwise it returns the interleaved text and image blocks, reading and
// base64-encoding each referenced file. It returns an error if any referenced
// file cannot be read, so the caller can surface it instead of sending a prompt
// that silently omits the image.
//
// The @image:<path> form ends at whitespace, so text typed immediately after a
// reference (or a second @image: token with no space between) falls inside the
// matched token. The longest prefix that names a readable image is taken as the
// path and the remainder stays in the surrounding text; an intact path is tried
// first, so a file that exists as a whole is never split.
func BuildUserContent(prompt string) (agentcore.ContentList, error) {
	var content agentcore.ContentList
	// addText appends a text block for the given [lo,hi) slice of prompt,
	// trimming surrounding whitespace and skipping empties so we don't emit
	// blank text blocks around the references.
	addText := func(lo, hi int) {
		if lo >= hi {
			return
		}
		if t := strings.TrimSpace(prompt[lo:hi]); t != "" {
			content = append(content, agentcore.NewTextContent(t))
		}
	}

	pos := 0
	for pos < len(prompt) {
		loc := imageRefPattern.FindStringSubmatchIndex(prompt[pos:])
		if loc == nil {
			break
		}
		start, end := pos+loc[0], pos+loc[1]
		addText(pos, start)
		if loc[2] >= 0 {
			// Markdown form: the path is delimited by parentheses.
			path := strings.TrimSpace(prompt[pos+loc[2] : pos+loc[3]])
			img, err := loadImageContent(path)
			if err != nil {
				return nil, err
			}
			content = append(content, img)
			pos = end
			continue
		}
		// @image:<path> runs to whitespace. Take the longest prefix that is a
		// readable image and leave any trailing text in the prompt stream.
		tokStart, tokEnd := pos+loc[4], pos+loc[5]
		img, n, err := loadImagePrefix(prompt[tokStart:tokEnd])
		if err != nil {
			return nil, err
		}
		content = append(content, img)
		pos = tokStart + n
	}
	addText(pos, len(prompt))

	if len(content) == 0 {
		content = agentcore.ContentList{agentcore.NewTextContent("")}
	}
	return content, nil
}

// loadImagePrefix resolves the longest prefix of an @image token that names a
// readable image and returns the number of bytes of the token it consumed. The
// whole token is tried first so an intact path is never split; progressively
// shorter prefixes (at rune boundaries) cover text typed right after the
// reference with no separating whitespace. The full token's error is returned
// when no prefix resolves.
func loadImagePrefix(token string) (agentcore.ImageContent, int, error) {
	img, err := loadImageContent(token)
	if err == nil {
		return img, len(token), nil
	}
	firstErr := err
	for n := len(token); n > 0; {
		_, size := utf8.DecodeLastRuneInString(token[:n])
		n -= size
		if n == 0 {
			break
		}
		if candidate, cerr := loadImageContent(token[:n]); cerr == nil {
			return candidate, n, nil
		}
	}
	return agentcore.ImageContent{}, 0, firstErr
}

// loadImageContent reads an image file and returns an ImageContent with the
// data base64-encoded and the mime type sniffed from the file extension (with a
// content-sniff fallback). It errors if the file cannot be read or is not a
// recognizable image type.
func loadImageContent(path string) (agentcore.ImageContent, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return agentcore.ImageContent{}, fmt.Errorf("read image %q: %w", path, err)
	}
	mime := mimeFromPath(path)
	if mime == "" {
		// Fall back to content sniffing when the extension is unknown.
		mime = http.DetectContentType(data)
	}
	if !strings.HasPrefix(mime, "image/") {
		return agentcore.ImageContent{}, fmt.Errorf("%q is not a recognized image (detected %q)", path, mime)
	}
	enc := base64.StdEncoding.EncodeToString(data)
	return agentcore.NewImageContent(enc, mime), nil
}

// LoadImageContent reads one operator-selected local image for GUI and SDK
// front-ends that already have a path and therefore do not need prompt syntax.
func LoadImageContent(path string) (agentcore.ImageContent, error) {
	return loadImageContent(path)
}

// mimeFromPath maps a file extension to an image mime type. It returns "" for
// unknown extensions so the caller can fall back to content sniffing.
func mimeFromPath(path string) string {
	lower := strings.ToLower(path)
	switch {
	case strings.HasSuffix(lower, ".png"):
		return "image/png"
	case strings.HasSuffix(lower, ".jpg"), strings.HasSuffix(lower, ".jpeg"):
		return "image/jpeg"
	case strings.HasSuffix(lower, ".gif"):
		return "image/gif"
	case strings.HasSuffix(lower, ".webp"):
		return "image/webp"
	default:
		return ""
	}
}
