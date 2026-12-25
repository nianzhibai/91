// Package hlsplaylist rewrites HLS resource references without changing media
// metadata, byte ranges, encryption attributes or rendition groups.
package hlsplaylist

import (
	"errors"
	"regexp"
	"strings"
)

var uriAttribute = regexp.MustCompile(`([:,]\s*)(?:URI|SERVER-URI)="([^"]*)"`)

// Rewrite applies resolve to URI lines and URI attributes, including alternative
// audio, encryption keys and initialization maps. resolve owns URL policy.
func Rewrite(playlist string, resolve func(string) (string, error)) (string, error) {
	if !strings.HasPrefix(strings.TrimSpace(playlist), "#EXTM3U") {
		return "", errors.New("invalid HLS playlist")
	}
	var out strings.Builder
	out.Grow(len(playlist) + 256)
	rem := playlist
	for {
		idx := strings.IndexByte(rem, '\n')
		var line string
		hasNL := idx >= 0
		if hasNL {
			line = rem[:idx]
			rem = rem[idx+1:]
		} else {
			line = rem
		}
		text := strings.TrimSpace(line)
		switch {
		case text == "":
			out.WriteString(line)
		case !strings.HasPrefix(text, "#"):
			local, err := resolve(text)
			if err != nil {
				return "", err
			}
			out.WriteString(local)
		case !strings.HasPrefix(text, "#EXT") || !strings.Contains(line, `URI="`):
			out.WriteString(line)
		default:
			matches := uriAttribute.FindAllStringSubmatchIndex(line, -1)
			if len(matches) == 0 {
				out.WriteString(line)
			} else {
				pos := 0
				for _, m := range matches {
					local, err := resolve(line[m[4]:m[5]])
					if err != nil {
						return "", err
					}
					out.WriteString(line[pos:m[4]])
					out.WriteString(local)
					pos = m[5]
				}
				out.WriteString(line[pos:])
			}
		}
		if hasNL {
			out.WriteByte('\n')
		} else {
			break
		}
	}
	return out.String(), nil
}
