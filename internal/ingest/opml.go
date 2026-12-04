package ingest

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// OPMLEntry represents a single feed subscription in an OPML 2.0 document.
type OPMLEntry struct {
	Name    string
	URL     string
	HTMLURL string
	Kind    string // "rss", "atom", "jsonfeed", or "auto"
}

// OPMLParseResult holds parsed HTTP/HTTPS feed entries and counts of skipped items.
type OPMLParseResult struct {
	Title           string
	Entries         []OPMLEntry
	DuplicateInFile int
	InvalidURLs     int
}

// ParseOPML parses an OPML 1.0/2.0 document, recursively walking nested <outline> groups.
// Only valid http:// and https:// xmlUrl entries are returned; duplicates within the document
// and non-HTTP(S) URLs are counted and skipped.
func ParseOPML(data []byte) (OPMLParseResult, error) {
	trimmed := bytes.TrimSpace(stripUTF8BOM(data))
	if len(trimmed) == 0 {
		return OPMLParseResult{}, errors.New("empty OPML document")
	}

	dec := xml.NewDecoder(bytes.NewReader(trimmed))

	// Verify the root element is <opml>.
	foundRoot := false
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return OPMLParseResult{}, errors.New("no root XML element found")
		}
		if err != nil {
			return OPMLParseResult{}, fmt.Errorf("parse OPML: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if !strings.EqualFold(se.Name.Local, "opml") {
			return OPMLParseResult{}, fmt.Errorf("expected <opml> root element, got <%s>", se.Name.Local)
		}
		foundRoot = true
		break
	}
	if !foundRoot {
		return OPMLParseResult{}, errors.New("missing <opml> root element")
	}

	var (
		res       OPMLParseResult
		seenURL   = make(map[string]struct{})
		inHead    bool
		bodyDepth int
		seenBody  bool
	)

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return OPMLParseResult{}, fmt.Errorf("parse OPML: %w", err)
		}

		switch t := tok.(type) {
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			switch {
			case local == "head":
				inHead = true
			case local == "title" && inHead && res.Title == "":
				raw, err := readElementText(dec)
				if err != nil {
					return OPMLParseResult{}, fmt.Errorf("parse OPML title: %w", err)
				}
				res.Title = CleanWhitespace(raw)
			case local == "body":
				bodyDepth++
				seenBody = true
			case local == "outline" && bodyDepth > 0:
				var xmlURL, htmlURL, title, text, typ string
				for _, a := range t.Attr {
					switch strings.ToLower(a.Name.Local) {
					case "xmlurl":
						xmlURL = strings.TrimSpace(a.Value)
					case "htmlurl":
						htmlURL = strings.TrimSpace(a.Value)
					case "title":
						title = CleanWhitespace(a.Value)
					case "text":
						text = CleanWhitespace(a.Value)
					case "type":
						typ = strings.ToLower(strings.TrimSpace(a.Value))
					}
				}
				if xmlURL == "" {
					// Folder/category container outline — children will be visited naturally.
					continue
				}
				if _, err := ValidateHTTPURL(xmlURL); err != nil {
					res.InvalidURLs++
					continue
				}
				if _, dup := seenURL[xmlURL]; dup {
					res.DuplicateInFile++
					continue
				}
				seenURL[xmlURL] = struct{}{}

				name := title
				if name == "" {
					name = text
				}
				if name == "" {
					name = xmlURL
				}

				if htmlURL != "" {
					if _, err := ValidateHTTPURL(htmlURL); err != nil {
						htmlURL = ""
					}
				}

				res.Entries = append(res.Entries, OPMLEntry{
					Name:    name,
					URL:     xmlURL,
					HTMLURL: htmlURL,
					Kind:    normalizeOPMLKind(typ),
				})
			}

		case xml.EndElement:
			local := strings.ToLower(t.Name.Local)
			switch local {
			case "head":
				inHead = false
			case "body":
				if bodyDepth > 0 {
					bodyDepth--
				}
			}
		}
	}

	if !seenBody {
		return OPMLParseResult{}, errors.New("OPML document missing <body> element")
	}

	return res, nil
}

func normalizeOPMLKind(raw string) string {
	switch NormalizeSourceKind(raw) {
	case SourceKindRSS:
		return SourceKindRSS
	case SourceKindAtom:
		return SourceKindAtom
	case SourceKindJSONFeed:
		return SourceKindJSONFeed
	case SourceKindReddit:
		return SourceKindReddit
	case SourceKindLemmy:
		return SourceKindLemmy
	case SourceKindGitHubReleases:
		return SourceKindGitHubReleases
	case SourceKindMastodon:
		return SourceKindMastodon
	case SourceKindBluesky:
		return SourceKindBluesky
	default:
		return SourceKindAuto
	}
}

type opmlDocument struct {
	XMLName xml.Name `xml:"opml"`
	Version string   `xml:"version,attr"`
	Head    opmlHead `xml:"head"`
	Body    opmlBody `xml:"body"`
}

type opmlHead struct {
	Title       string `xml:"title"`
	DateCreated string `xml:"dateCreated,omitempty"`
}

type opmlBody struct {
	Outlines []opmlOutline `xml:"outline"`
}

type opmlOutline struct {
	Type    string `xml:"type,attr"`
	Text    string `xml:"text,attr"`
	Title   string `xml:"title,attr,omitempty"`
	XMLURL  string `xml:"xmlUrl,attr"`
	HTMLURL string `xml:"htmlUrl,attr,omitempty"`
}

// MarshalOPML serializes feed entries into a valid UTF-8 OPML 2.0 XML document.
func MarshalOPML(title string, entries []OPMLEntry, createdAt time.Time) ([]byte, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		title = "OpenLede Sources"
	}
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	outlines := make([]opmlOutline, 0, len(entries))
	for _, entry := range entries {
		u := strings.TrimSpace(entry.URL)
		if u == "" {
			continue
		}
		name := strings.TrimSpace(entry.Name)
		if name == "" {
			name = u
		}
		outlineType := "rss"
		if normKind := NormalizeSourceKind(entry.Kind); !IsStandardFeedKind(normKind) {
			outlineType = normKind
		}
		outlines = append(outlines, opmlOutline{
			Type:    outlineType,
			Text:    name,
			Title:   name,
			XMLURL:  u,
			HTMLURL: strings.TrimSpace(entry.HTMLURL),
		})
	}

	doc := opmlDocument{
		Version: "2.0",
		Head: opmlHead{
			Title:       title,
			DateCreated: createdAt.UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT"),
		},
		Body: opmlBody{
			Outlines: outlines,
		},
	}

	body, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal OPML: %w", err)
	}
	var out bytes.Buffer
	out.WriteString(xml.Header)
	out.Write(body)
	out.WriteByte('\n')
	return out.Bytes(), nil
}
