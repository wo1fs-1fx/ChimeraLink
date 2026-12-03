package peer

import (
	"encoding/json"
	"errors"
	"io"
	"strings"

	"chimeralink/internal/protocol"
)

// Offer decoding errors, besides those of the body reader and encoding/json.
var (
	// errTooManyFiles: the offer's "files" array goes on after protocol.MaxFiles
	// elements. Decoding stops before the next element is read.
	errTooManyFiles = errors.New("peer: the offer lists too many files")
	// errNotObject: the offer, or an element of its "files" array, is not a JSON
	// object (or "files" is neither an array nor null).
	errNotObject = errors.New("peer: the offer is not made of JSON objects where it must be")
	// errTrailingData: something other than whitespace follows the offer.
	errTrailingData = errors.New("peer: unexpected data after the offer")
)

// decodeOffer decodes one protocol.Offer from r as the body arrives, so that the memory
// it needs is bounded by what the offer holds rather than by its size in bytes: a
// manifest of 64 MiB of tiny entries ({} or 0, two or three bytes each) would
// otherwise become tens of millions of 40-byte entries before anything could count
// them.
//
// The offer must be a JSON object (else errNotObject). Its "files" member must be null
// or an array whose elements are objects, at most protocol.MaxFiles of them: decoding
// ends with errTooManyFiles as soon as element MaxFiles+1 starts (before it is read),
// and with an error at an element that is not an object (errNotObject for null, an
// encoding/json type error otherwise). Everything else decodes like encoding/json
// decoding the whole body into a protocol.Offer: keys match field names
// case-insensitively, unknown members are ignored (their syntax is still checked;
// nothing is built from them), a repeated member decodes over the earlier one, and
// nothing but whitespace may follow the object (errTrailingData). Errors of r
// (http.MaxBytesError, timeouts) are passed on; errors.As finds them.
func decodeOffer(r io.Reader) (*protocol.Offer, error) {
	dec := json.NewDecoder(r)
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok != json.Delim('{') {
		return nil, errNotObject
	}
	var o protocol.Offer
	var files manifest
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := tok.(string) // a member name: Token returns a string or an error here
		switch {
		case strings.EqualFold(key, "files"):
			err = files.decode(dec)
		case strings.EqualFold(key, "transfer_id"):
			err = dec.Decode(&o.TransferID)
		case strings.EqualFold(key, "sender"):
			err = dec.Decode(&o.Sender)
		case strings.EqualFold(key, "kind"):
			err = dec.Decode(&o.Kind)
		case strings.EqualFold(key, "total_size"):
			err = dec.Decode(&o.TotalSize)
		case strings.EqualFold(key, "text"):
			err = dec.Decode(&o.Text)
		default:
			err = dec.Decode(&skipValue{})
		}
		if err != nil {
			return nil, err
		}
	}
	if _, err := dec.Token(); err != nil { // the closing '}' (or a syntax error)
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return nil, errTrailingData
		}
		return nil, err
	}
	o.Files = files.slice()
	return &o, nil
}

// skipValue is an encoding/json Unmarshaler that ignores the value it is given: the
// decoder has checked its syntax, and nothing is built from it.
type skipValue struct{}

func (*skipValue) UnmarshalJSON([]byte) error { return nil }

// Chunk sizes of a manifest being decoded, in entries (40 bytes each): the first chunk
// holds manifestFirstChunk entries and each further one twice as many as the one
// before, up to manifestMaxChunk.
const (
	manifestFirstChunk = 64
	manifestMaxChunk   = 4096
)

// manifest collects the entries of an offer's "files" array in chunks while they are
// decoded, so a long manifest is never copied while it grows and the final slice has
// exactly the right length and capacity.
type manifest struct {
	set    bool                   // the latest "files" member was an array (else null or absent: nil)
	n      int                    // number of entries in that array
	chunks [][]protocol.FileEntry // storage; a repeated "files" array decodes over it
	ci, cj int                    // cursor: chunk and index of the next entry
}

// decode reads the value of a "files" member: null, or an array of at most
// protocol.MaxFiles objects. Like encoding/json decoding into a slice, a repeated
// array decodes its element i over what an earlier array left at index i, and null or
// an empty array drops the earlier entries.
func (m *manifest) decode(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch tok {
	case nil: // null
		*m = manifest{}
		return nil
	case json.Delim('['):
	default:
		return errNotObject
	}
	m.ci, m.cj = 0, 0
	n := 0
	var p *protocol.FileEntry // for a null element, Decode sets it to nil
	for dec.More() {
		if n == protocol.MaxFiles {
			return errTooManyFiles
		}
		p = m.next()
		// A non-object element fails with a type error; null sets p to nil.
		if err := dec.Decode(&p); err != nil {
			return err
		}
		if p == nil {
			return errNotObject
		}
		n++
	}
	if _, err := dec.Token(); err != nil { // the closing ']' (or a syntax error)
		return err
	}
	m.set, m.n = true, n
	if n == 0 {
		m.chunks = nil
	}
	return nil
}

// next returns the storage of the next entry of the array being decoded, adding a
// zeroed chunk when the cursor is past the chunks allocated so far.
func (m *manifest) next() *protocol.FileEntry {
	if m.ci < len(m.chunks) && m.cj == len(m.chunks[m.ci]) {
		m.ci, m.cj = m.ci+1, 0
	}
	if m.ci == len(m.chunks) {
		size := min(manifestFirstChunk<<len(m.chunks), manifestMaxChunk)
		m.chunks = append(m.chunks, make([]protocol.FileEntry, size))
	}
	p := &m.chunks[m.ci][m.cj]
	m.cj++
	return p
}

// slice returns the entries of the latest "files" array (nil if there was none or it
// was null; empty, not nil, for an empty array).
func (m *manifest) slice() []protocol.FileEntry {
	if !m.set {
		return nil
	}
	files := make([]protocol.FileEntry, m.n)
	rest := files
	for _, c := range m.chunks {
		if len(rest) == 0 {
			break
		}
		rest = rest[copy(rest, c):]
	}
	return files
}
