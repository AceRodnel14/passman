package main

import (
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"
)

const (
	appIconPrefix   = "data:image/svg+xml;base64,"
	maxAppIconBytes = 32 << 10
)

var disallowedSVGElements = map[string]bool{
	"script":        true,
	"foreignobject": true,
	"iframe":        true,
	"object":        true,
	"embed":         true,
	"applet":        true,
	"base":          true,
}

// validateAppIcon checks an optional base64 SVG data URI for the custom app
// icon. A nil or empty value resets to the built-in icon and returns "".
func validateAppIcon(icon *string) (string, error) {
	if icon == nil || *icon == "" {
		return "", nil
	}
	b64, ok := strings.CutPrefix(*icon, appIconPrefix)
	if !ok {
		return "", errors.New("App icon must be an SVG data URI.")
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", errors.New("App icon has invalid base64 data.")
	}
	if len(raw) == 0 {
		return "", errors.New("App icon SVG is empty.")
	}
	if len(raw) > maxAppIconBytes {
		return "", errors.New("App icon SVG must be at most 32 KB.")
	}
	if !utf8.Valid(raw) {
		return "", errors.New("App icon SVG must be valid UTF-8.")
	}

	dec := xml.NewDecoder(bytes.NewReader(raw))
	sawRoot := false
	depth := 0
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", errors.New("App icon is not valid SVG XML.")
		}
		switch t := tok.(type) {
		case xml.Directive:
			return "", errors.New("App icon SVG must not contain XML directives.")
		case xml.ProcInst:
			if !strings.EqualFold(t.Target, "xml") {
				return "", errors.New("App icon SVG contains a disallowed processing instruction.")
			}
		case xml.StartElement:
			if !sawRoot {
				if !strings.EqualFold(t.Name.Local, "svg") {
					return "", errors.New("App icon root element must be <svg>.")
				}
				sawRoot = true
			} else if depth == 0 {
				return "", errors.New("App icon SVG must have a single root element.")
			}
			depth++
			if disallowedSVGElements[strings.ToLower(t.Name.Local)] {
				return "", errors.New("App icon SVG contains a disallowed element.")
			}
			for _, attr := range t.Attr {
				local := strings.ToLower(attr.Name.Local)
				if strings.HasPrefix(local, "on") {
					return "", errors.New("App icon SVG must not contain event handler attributes.")
				}
				if local == "href" {
					val := strings.TrimSpace(attr.Value)
					if !strings.HasPrefix(val, "#") {
						return "", errors.New("App icon SVG must not contain external href links.")
					}
				}
			}
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(t)) > 0 {
				return "", errors.New("App icon is not valid SVG XML.")
			}
		case xml.EndElement:
			depth--
		}
	}
	if !sawRoot {
		return "", errors.New("App icon must be an SVG image.")
	}
	return appIconPrefix + base64.StdEncoding.EncodeToString(raw), nil
}

func (a *App) handleSetAppIcon(w http.ResponseWriter, r *http.Request, _ *Session) {
	var req struct {
		Icon *string `json:"icon"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	icon, err := validateAppIcon(req.Icon)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := setAppIcon(r.Context(), a.db(), icon); err != nil {
		serverError(w, err)
		return
	}
	var iconPtr *string
	if icon != "" {
		iconPtr = &icon
	}
	writeJSON(w, http.StatusOK, map[string]any{"icon": iconPtr})
}
