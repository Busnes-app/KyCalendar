package api

import (
	"bytes"
	"encoding/xml"
	"io"
	"mime"
	"net/http"
	"strconv"
)

// CalDAV request XML limits (H8). The fork's decoders (RawXMLValue, the filter and comp
// decoders, the structs) recurse or allocate per element, so a body's shape is checked once in
// one streaming pass before any of them runs. A multiget holds every object it names until the
// whole multistatus is written, so it names at most davMaxMultigetHrefs distinct resources.
const (
	davMaxXMLBytes       = 128 << 10
	davMaxXMLDepth       = 32
	davMaxXMLElements    = 4096
	davMaxMultigetHrefs  = 200
	caldavNamespace      = "urn:ietf:params:xml:ns:caldav"
	davNamespace         = "DAV:"
	davMultigetLocalName = "calendar-multiget"
)

func davXMLBody(r *http.Request) bool {
	t, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return t == "application/xml" || t == "text/xml"
}

// guardXMLBody answers 413 or 400 for a body past the limits, and puts the bytes back otherwise.
func guardXMLBody(w http.ResponseWriter, r *http.Request) bool {
	raw, err := io.ReadAll(io.LimitReader(r.Body, davMaxXMLBytes+1))
	if err != nil {
		http.Error(w, "webdav: failed to read body", http.StatusBadRequest)
		return false
	}
	if len(raw) > davMaxXMLBytes {
		http.Error(w, "webdav: XML request body over "+strconv.Itoa(davMaxXMLBytes)+" bytes", http.StatusRequestEntityTooLarge)
		return false
	}
	if msg := xmlShape(raw); msg != "" {
		http.Error(w, "webdav: "+msg, http.StatusBadRequest)
		return false
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	return true
}

// xmlShape is why body is refused, or "". A body that does not parse is left to the fork's own
// answer.
func xmlShape(body []byte) string {
	d := xml.NewDecoder(bytes.NewReader(body))
	depth, elements, multiget, inHref := 0, 0, false, false
	var href []byte
	hrefs := map[string]bool{}
	for {
		tok, err := d.Token()
		if err != nil {
			return ""
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			elements++
			switch {
			case depth > davMaxXMLDepth:
				return "XML nested deeper than " + strconv.Itoa(davMaxXMLDepth)
			case elements > davMaxXMLElements:
				return "XML has more than " + strconv.Itoa(davMaxXMLElements) + " elements"
			}
			if depth == 1 {
				multiget = t.Name.Space == caldavNamespace && t.Name.Local == davMultigetLocalName
			}
			if multiget && depth == 2 {
				inHref, href = t.Name.Space == davNamespace && t.Name.Local == "href", href[:0]
			}
		case xml.CharData:
			// Only an href's own text, as the decoder reads it; markup inside it changes nothing.
			if inHref && depth == 2 {
				href = append(href, t...)
			}
		case xml.EndElement:
			if inHref && depth == 2 {
				hrefs[string(bytes.TrimSpace(href))] = true
				if len(hrefs) > davMaxMultigetHrefs {
					return "calendar-multiget names more than " + strconv.Itoa(davMaxMultigetHrefs) + " resources"
				}
				inHref = false
			}
			depth--
		}
	}
}
