package peer

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"chimeralink/internal/identity"
	"chimeralink/internal/protocol"
)

// manifestOffer returns an offer body whose "files" array holds n copies of entry,
// followed by tail (which must close the array and the object).
func manifestOffer(entry string, n int, tail string) []byte {
	var b bytes.Buffer
	b.Grow(64 + n*(len(entry)+1) + len(tail))
	b.WriteString(`{"transfer_id":"` + protocol.NewID() + `","kind":"files","total_size":0,"files":[`)
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(entry)
	}
	b.WriteString(tail)
	return b.Bytes()
}

// postOffer sends body as an offer on a new connection presenting id's certificate and
// reads the answer. The body is written in the background: the server may answer (and
// close the connection) before it has read all of it, so write errors are ignored.
func postOffer(t *testing.T, addr string, id *identity.Identity, body []byte) (*http.Response, protocol.OfferResponse) {
	t.Helper()
	c := dialRaw(t, addr, id)
	written := make(chan struct{})
	go func() {
		defer close(written)
		fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: peer\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", protocol.PathTransfers, len(body))
		c.Write(body)
	}()
	t.Cleanup(func() { c.Close(); <-written })
	return readOfferAnswer(t, c, bufio.NewReader(c), 60*time.Second)
}

// An untrusted offer whose "files" array is made of tiny entries ("{}" or "0", 2 or 3
// bytes each) used to be read and decoded in full before anything counted its
// entries: a 16 MiB body became millions of 40-byte entries, 1.3 to 3.2 GB of
// allocations. Now decoding stops as soon as entry MaxFiles+1 (or an entry that is not
// an object) appears: the server allocates at most a small multiple of MaxFiles
// entries, answers 400 at once without reading the rest, and never calls the handler.
// OFFER_TEST_MIB sets the body size (default 16).
func TestTinyEntryOfferMemoryIsBounded(t *testing.T) {
	sizeMiB := 16
	if v, err := strconv.Atoi(os.Getenv("OFFER_TEST_MIB")); err == nil && v > 0 {
		sizeMiB = v
	}
	const entrySize = int(unsafe.Sizeof(protocol.FileEntry{}))
	limit := uint64(3 * protocol.MaxFiles * entrySize)
	for _, tc := range []struct{ entry, reason string }{
		{"{}", "invalid offer: more than 200000 files"},
		{`{"path":"a"}`, "invalid offer: more than 200000 files"},
		{"0", "invalid offer: malformed JSON"},
		{"null", "invalid offer: malformed JSON"},
	} {
		t.Run(tc.entry, func(t *testing.T) {
			e := newEnv(t)
			evil := newIdentity(t)
			n := (sizeMiB<<20 - 100) / (len(tc.entry) + 1)
			body := manifestOffer(tc.entry, n, "]}")

			runtime.GC()
			var before runtime.MemStats
			runtime.ReadMemStats(&before)
			var peak atomic.Uint64
			stop := make(chan struct{})
			sampled := make(chan struct{})
			go func() {
				defer close(sampled)
				var m runtime.MemStats
				for {
					select {
					case <-stop:
						return
					case <-time.After(5 * time.Millisecond):
					}
					runtime.ReadMemStats(&m)
					if m.HeapInuse > peak.Load() {
						peak.Store(m.HeapInuse)
					}
				}
			}()
			start := time.Now()
			resp, out := postOffer(t, e.addr, evil, body)
			took := time.Since(start)
			close(stop)
			<-sampled
			var after runtime.MemStats
			runtime.ReadMemStats(&after)
			alloc := after.TotalAlloc - before.TotalAlloc
			t.Logf("one untrusted %d MiB offer of %d entries %q: HTTP %d %q after %v; allocated %d KiB (limit %d KiB), peak heap in use %d MiB",
				sizeMiB, n, tc.entry, resp.StatusCode, out.Reason, took.Round(time.Millisecond), alloc>>10, limit>>10, peak.Load()>>20)
			if resp.StatusCode != http.StatusBadRequest || out.Status != protocol.StatusError || out.Reason != tc.reason || !resp.Close {
				t.Errorf("answer %d %+v close=%v, want 400 %q and a closed connection", resp.StatusCode, out, resp.Close, tc.reason)
			}
			// Under the race detector, sync.Pool drops pooled values on purpose, and
			// encoding/json decodes each element with a pooled decoder: allocations
			// are not representative there (TestDecodeOfferStopsAtTheFirstExtraEntry
			// still shows that decoding stops early).
			if alloc > limit && !raceEnabled {
				t.Errorf("decoding a %d MiB offer of tiny entries allocated %d KiB, want at most %d KiB (3 × %d entries of %d bytes)",
					sizeMiB, alloc>>10, limit>>10, protocol.MaxFiles, entrySize)
			}
			if took > 10*time.Second {
				t.Errorf("answered after %v", took)
			}
			if n := e.h.offersFrom(evil.ID); n != 0 {
				t.Errorf("the offer reached the handler %d times", n)
			}
		})
	}
}

// byteCounter counts the bytes read from r.
type byteCounter struct {
	r io.Reader
	n int
}

func (b *byteCounter) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.n += n
	return n, err
}

// A manifest of exactly MaxFiles entries is decoded (into a slice of exactly that
// length and capacity); with one more entry, decoding stops before that entry is read,
// however much follows.
func TestDecodeOfferStopsAtTheFirstExtraEntry(t *testing.T) {
	for _, entry := range []string{"{}", `{"path":"Photos/a.jpg","size":12,"mtime":1700000000000}`} {
		body := manifestOffer(entry, protocol.MaxFiles, "]}")
		o, err := decodeOffer(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("%d entries %s: %v", protocol.MaxFiles, entry, err)
		}
		var want protocol.FileEntry
		if err := json.Unmarshal([]byte(entry), &want); err != nil {
			t.Fatal(err)
		}
		if len(o.Files) != protocol.MaxFiles || cap(o.Files) != protocol.MaxFiles || o.Files[0] != want || o.Files[protocol.MaxFiles-1] != want {
			t.Errorf("%d entries %s: decoded %d (cap %d), last %+v", protocol.MaxFiles, entry, len(o.Files), cap(o.Files), o.Files[len(o.Files)-1])
		}

		head := len(manifestOffer(entry, 0, ""))
		body = manifestOffer(entry, protocol.MaxFiles+1_000_000, "]}")
		r := &byteCounter{r: bytes.NewReader(body)}
		if _, err := decodeOffer(r); !errors.Is(err, errTooManyFiles) {
			t.Fatalf("%d entries %s: %v, want errTooManyFiles", protocol.MaxFiles+1_000_000, entry, err)
		}
		extra := head + protocol.MaxFiles*(len(entry)+1) // where entry MaxFiles+1 starts
		if r.n > extra+16<<10 {
			t.Errorf("entries %s: read %d bytes of %d; entry %d starts at byte %d", entry, r.n, len(body), protocol.MaxFiles+1, extra)
		}
	}
}

// What decodeOffer turns down: anything but an object at the top, a "files" member
// that is neither an array nor null, an element that is not an object (null too), data
// after the offer, and everything encoding/json turns down.
func TestDecodeOfferRejects(t *testing.T) {
	for _, tc := range []struct {
		body string
		want error // nil: any error
	}{
		{"", io.EOF},
		{"  ", io.EOF},
		{"null", errNotObject},
		{`[{}]`, errNotObject},
		{`"x"`, errNotObject},
		{`12`, errNotObject},
		{`true`, errNotObject},
		{`{"files":[0]}`, nil},
		{`{"files":["a"]}`, nil},
		{`{"files":[null]}`, errNotObject},
		{`{"files":[{},null]}`, errNotObject},
		{`{"files":[[]]}`, nil},
		{`{"files":[true]}`, nil},
		{`{"files":[{},{},0]}`, nil},
		{`{"files":{}}`, errNotObject},
		{`{"files":{"path":"a"}}`, errNotObject},
		{`{"files":"a"}`, errNotObject},
		{`{"files":1}`, errNotObject},
		{`{"files":false}`, errNotObject},
		{`{"Files":[1]}`, nil},
		{`{} {}`, errTrailingData},
		{`{}{}`, errTrailingData},
		{`{} x`, nil},
		{`{} ]`, nil},
		{`{"files":[{}`, nil},
		{`{"files":[{}]`, nil},
		{`{"transfer_id":"x"`, nil},
		{`{"files" []}`, nil},
		{`{"files":[{} {}]}`, nil},
		{`{"files":[{},]}`, nil},
		{`{"files":[,{}]}`, nil},
		{`{"kind":"files",}`, nil},
		{`{,"kind":"files"}`, nil},
		{`{"kind":"files" "text":"x"}`, nil},
		{`{1:2}`, nil},
		{`{"total_size":"12"}`, nil},
		{`{"total_size":1.5}`, nil},
		{`{"total_size":1e3}`, nil},
		{`{"total_size":99999999999999999999}`, nil},
		{`{"files":[{"size":"1"}]}`, nil},
		{`{"files":[{"dir":1}]}`, nil},
		{`{"files":[{"path":2}]}`, nil},
		{`{"sender":[]}`, nil},
		{`{"sender":{"port":"x"}}`, nil},
		{`{"text":1}`, nil},
		{`{"kind":{}}`, nil},
		{`{"transfer_id":["x"]}`, nil},
		{`{"x":[1,}`, nil},
		{`{"x":tru}`, nil},
		{`{"x":"unterminated}`, nil},
		{"{\"x\":\"control\x01char\"}", nil},
		{`{"files":[{}],"files":[0]}`, nil},
		{"\xef\xbb\xbf{}", nil}, // a byte order mark is not JSON
	} {
		o, err := decodeOffer(strings.NewReader(tc.body))
		switch {
		case err == nil:
			t.Errorf("%q: decoded %+v, want an error", tc.body, o)
		case tc.want != nil && !errors.Is(err, tc.want):
			t.Errorf("%q: %v, want %v", tc.body, err, tc.want)
		case errors.Is(err, errTooManyFiles):
			t.Errorf("%q: %v", tc.body, err)
		}
	}
}

// decodeOfferSeeds are offers that both decodeOffer and encoding/json accept.
var decodeOfferSeeds = []string{
	`{}`,
	" \t\r\n{ } \n",
	`{"files":null}`,
	`{"files":[]}`,
	`{"files":[{}]}`,
	`{"FILES":[{"PATH":"x","Size":1}],"Transfer_ID":"t","KIND":"files","Total_Size":1,"TEXT":"x","SENDER":{"ID":"i"}}`,
	"{\"file\u017f\":[{\"path\":\"x\"}]}",      // ſ folds to s
	"{\"\u212aind\":\"text\",\"text\":\"hi\"}", // the Kelvin sign folds to k
	`{"files":[{"path":"a","size":1,"path":"b"}]}`,
	`{"files":[{"path":"a","size":1},{"path":"b"}],"files":[{"path":"c"}]}`,
	`{"files":[{"path":"a","size":1},{"path":"b","size":2}],"files":[{"path":"c"}],"files":[{},{}]}`,
	`{"files":[{"path":"a","size":1}],"files":[],"files":[{}]}`,
	`{"files":[{"path":"a","size":1}],"files":null,"files":[{}]}`,
	`{"files":[{"path":"a","size":1}],"files":[]}`,
	`{"sender":{"id":"a","port":1},"sender":{"name":"b"}}`,
	`{"sender":null,"text":null,"total_size":null,"kind":null,"transfer_id":null,"files":null}`,
	`{"transfer_id":"a","transfer_id":"b","total_size":1,"total_size":2}`,
	`{"x":1,"y":[1,{"z":null}],"w":{"files":[0]},"files":[{"q":[{}],"path":"p","r":"s"}],"v":"files"}`,
	`{"text":"\u00e9\ud83d\ude00 \"q\" \\ \/ \b\f\n\r\t"}`,
	`{"text":"\ud800 lone surrogate"}`,
	"{\"files\":[{\"path\":\"bad\xff\xfeutf8\"}],\"te\xffxt\":1}",
	`{"total_size":9223372036854775807,"files":[{"size":-9223372036854775808,"mtime":-5,"dir":true,"exec":false}]}`,
	`{"files":[{"size":0,"mtime":0,"dir":false,"exec":true,"path":""}]}`,
	`{"sender":{"id":"a","name":"n","platform":"linux","kind":"laptop","version":"1","protocol":1,"port":47474,"receive":"everyone","extra":[1]}}`,
}

// Everything other than these rules decodes exactly like encoding/json
// decoding the whole body into a protocol.Offer: case-insensitive member names, unknown
// members ignored, null leaving a field alone (or a slice nil), repeated members
// decoding over earlier ones, string escapes and invalid UTF-8.
func TestDecodeOfferMatchesEncodingJSON(t *testing.T) {
	full := protocol.Offer{
		TransferID: protocol.NewID(),
		Sender: protocol.DeviceInfo{ID: strings.Repeat("ab", 32), Name: "MacBook Pro", Platform: protocol.PlatformMac,
			Kind: "laptop", Version: "1.2.3", Protocol: protocol.Version, Port: 47474, Receive: protocol.ReceiveEveryone},
		Kind: protocol.KindFiles,
		Files: []protocol.FileEntry{
			{Path: "Photos/a.jpg", Size: 3, ModTime: 1_700_000_000_000, Exec: true},
			{Path: "Photos", Dir: true},
		},
		TotalSize: 3,
		Text:      "hello",
	}
	// Every field is set, so a field added to protocol.Offer, FileEntry or DeviceInfo
	// shows up here (and needs a case in decodeOffer if it is a member of Offer).
	for _, v := range []reflect.Value{reflect.ValueOf(full), reflect.ValueOf(full.Sender)} {
		for i := range v.NumField() {
			if v.Field(i).IsZero() {
				t.Fatalf("%s.%s is not set in this test", v.Type().Name(), v.Type().Field(i).Name)
			}
		}
	}
	ft := reflect.TypeFor[protocol.FileEntry]()
	for i := range ft.NumField() {
		if reflect.ValueOf(full.Files[0]).Field(i).IsZero() && reflect.ValueOf(full.Files[1]).Field(i).IsZero() {
			t.Fatalf("FileEntry.%s is not set in this test", ft.Field(i).Name)
		}
	}
	compact, _ := json.Marshal(full)
	indented, _ := json.MarshalIndent(full, "", "  ")
	for _, in := range append([]string{string(compact), string(indented)}, decodeOfferSeeds...) {
		var want protocol.Offer
		if err := json.Unmarshal([]byte(in), &want); err != nil {
			t.Fatalf("encoding/json rejects %q: %v", in, err)
		}
		got, err := decodeOffer(strings.NewReader(in))
		if err != nil {
			t.Errorf("%q: %v", in, err)
			continue
		}
		if !reflect.DeepEqual(*got, want) {
			t.Errorf("%q:\n got %#v\nwant %#v", in, *got, want)
		}
		if got.Files != nil && cap(got.Files) != len(got.Files) {
			t.Errorf("%q: %d files with capacity %d", in, len(got.Files), cap(got.Files))
		}
	}
	var o protocol.Offer
	if err := json.Unmarshal(compact, &o); err != nil || !reflect.DeepEqual(o, full) {
		t.Fatalf("round trip: %v", err)
	}
}

// FuzzDecodeOffer checks decodeOffer against encoding/json on arbitrary input: what it
// accepts, encoding/json decodes to the same offer; what it rejects, encoding/json
// rejects too, unless the input breaks one of the new rules (not an object where one
// is required, more than MaxFiles entries).
func FuzzDecodeOffer(f *testing.F) {
	for _, s := range decodeOfferSeeds {
		f.Add([]byte(s))
	}
	for _, s := range []string{`{"files":[0]}`, `{"files":[null]}`, `null`, `{} {}`, `{"files":{}}`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		got, err := decodeOffer(bytes.NewReader(data))
		var want protocol.Offer
		wantErr := json.Unmarshal(data, &want)
		switch {
		case err == nil && wantErr != nil:
			t.Fatalf("decodeOffer accepts what encoding/json rejects (%v): %q", wantErr, data)
		case err == nil && !reflect.DeepEqual(*got, want):
			t.Fatalf("%q:\n got %#v\nwant %#v", data, *got, want)
		case err != nil && wantErr == nil && !errors.Is(err, errNotObject) && !errors.Is(err, errTooManyFiles):
			t.Fatalf("decodeOffer rejects what encoding/json accepts (%v): %q", err, data)
		}
	})
}

// Over a real connection: an offer with one entry too many is answered 400 "invalid
// offer: more than 200000 files", one with an entry that is not an object 400 "invalid
// offer: malformed JSON", trusted sender or not; neither reaches the handler. An offer
// with exactly MaxFiles entries does.
func TestManifestRulesOverTheWire(t *testing.T) {
	e := newEnv(t)
	e.h.trusted = func(id string) bool { return id == e.client.ID }
	var files atomic.Int64
	e.h.offer = func(_ context.Context, _ string, o *protocol.Offer) (int, protocol.OfferResponse) {
		files.Store(int64(len(o.Files)))
		return http.StatusOK, protocol.OfferResponse{Status: protocol.StatusDeclined, Reason: "no thanks"}
	}
	stranger := newIdentity(t)
	for _, sender := range []*identity.Identity{e.client, stranger} {
		for _, tc := range []struct {
			body   []byte
			reason string
		}{
			{manifestOffer("{}", protocol.MaxFiles+1, "]}"), "invalid offer: more than 200000 files"},
			{manifestOffer("{}", 10, ",[]]}"), "invalid offer: malformed JSON"},
			{manifestOffer("{}", 10, ",null]}"), "invalid offer: malformed JSON"},
			{[]byte(`[{"transfer_id":"x"}]`), "invalid offer: malformed JSON"},
		} {
			resp, out := postOffer(t, e.addr, sender, tc.body)
			if resp.StatusCode != http.StatusBadRequest || out.Status != protocol.StatusError || out.Reason != tc.reason {
				t.Errorf("%d bytes: %d %+v, want 400 %q", len(tc.body), resp.StatusCode, out, tc.reason)
			}
		}
		if n := e.h.offersFrom(sender.ID); n != 0 {
			t.Errorf("invalid offers reached the handler %d times", n)
		}
		resp, out := postOffer(t, e.addr, sender, manifestOffer("{}", protocol.MaxFiles, "]}"))
		if resp.StatusCode != http.StatusOK || out.Status != protocol.StatusDeclined || files.Load() != protocol.MaxFiles {
			t.Errorf("an offer of exactly %d entries: %d %+v, handler saw %d", protocol.MaxFiles, resp.StatusCode, out, files.Load())
		}
	}
}
