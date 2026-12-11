// Package fastjsonpb decodes jsonpb formatted JSON into gogoproto messages.
//
// Each message type gets a decode plan built once with reflection, then input is
// decoded in a single pass with no intermediate maps. When the fast path can't
// match jsonpb exactly (unusual types, odd input, errors) it falls back to jsonpb,
// so results and error messages are always the same as jsonpb's.
package fastjsonpb

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/cosmos/gogoproto/jsonpb"
	"github.com/cosmos/gogoproto/proto"
	protov2 "google.golang.org/protobuf/proto"
)

// errFallback means the fast path gave up and jsonpb should decide.
var errFallback = errors.New("fastjsonpb: fallback to jsonpb")

// maxDepth bounds recursion on the fast path, deeper input goes to jsonpb.
const maxDepth = 64

// Unmarshaler decodes JSON into gogoproto messages. Options match jsonpb.Unmarshaler.
type Unmarshaler struct {
	// AllowUnknownFields ignores JSON fields that don't map to the message.
	AllowUnknownFields bool
	// AnyResolver resolves Any type URLs. Nil uses the gogoproto registry, like jsonpb.
	AnyResolver jsonpb.AnyResolver
}

// Unmarshal decodes one JSON value from bz into msg, ignoring anything after it
// like jsonpb.Unmarshaler.Unmarshal does.
func (u *Unmarshaler) Unmarshal(bz []byte, msg proto.Message) error {
	if u.TryUnmarshal(bz, msg) {
		return nil
	}
	ju := jsonpb.Unmarshaler{AllowUnknownFields: u.AllowUnknownFields, AnyResolver: u.AnyResolver}
	return ju.Unmarshal(bytes.NewReader(bz), msg)
}

// TryUnmarshal decodes bz into msg with only the fast path and reports whether it
// did. On false msg is left as it was, so the caller can use jsonpb instead.
// Unlike Unmarshal, bz must hold exactly one JSON value.
func (u *Unmarshaler) TryUnmarshal(bz []byte, msg proto.Message) bool {
	if _, ok := msg.(protov2.Message); ok {
		return false
	}
	rv := reflect.ValueOf(msg)
	// only zero messages, so a failed attempt can be undone with Reset
	if rv.Kind() != reflect.Pointer || rv.IsNil() || rv.Elem().Kind() != reflect.Struct || !rv.Elem().IsZero() {
		return false
	}
	d := decoder{buf: bz, u: u}
	err := structFn(planFor(rv.Elem().Type()))(&d, rv.Elem())
	if err == nil {
		d.ws()
		if d.pos == len(d.buf) {
			return true
		}
	}
	msg.Reset()
	return false
}

func decodeAny(d *decoder, v reflect.Value) error {
	if err := d.expect('{'); err != nil {
		return err
	}
	start := d.pos
	var (
		url     string
		mt      reflect.Type
		err     error
		resumed bool
	)
	// clients almost always send @type first, then nothing needs a second look
	if d.peek() == '"' {
		if key, kerr := d.readPlainString(); kerr == nil && string(key) == "@type" {
			if err := d.expect(':'); err != nil {
				return err
			}
			if url, mt, err = d.readType(); err != nil {
				return err
			}
			resumed = true
		}
	}
	if !resumed {
		d.pos = start
		if url, mt, err = d.findType(); err != nil {
			return err
		}
		d.pos = start
	}

	m := reflect.New(mt)
	if err := planFor(mt).decodeBody(d, m.Elem(), true, resumed); err != nil {
		return err
	}
	bz, err := proto.Marshal(m.Interface().(proto.Message))
	if err != nil {
		return errFallback
	}
	// same fields jsonpb sets: TypeUrl and Value
	v.Field(0).SetString(url)
	v.Field(1).SetBytes(bz)
	return nil
}

// findType scans an Any object for its @type member, cursor just past '{'.
func (d *decoder) findType() (string, reflect.Type, error) {
	var (
		url string
		mt  reflect.Type
	)
	if d.peek() == '}' {
		return "", nil, errFallback
	}
	for {
		key, err := d.readPlainString()
		if err != nil {
			return "", nil, err
		}
		if err := d.expect(':'); err != nil {
			return "", nil, err
		}
		if string(key) == "@type" {
			if mt != nil {
				return "", nil, errFallback
			}
			if url, mt, err = d.readType(); err != nil {
				return "", nil, err
			}
		} else if err := d.skipValue(); err != nil {
			return "", nil, err
		}
		switch d.peek() {
		case ',':
			d.pos++
		case '}':
			if mt == nil {
				return "", nil, errFallback
			}
			return url, mt, nil
		default:
			return "", nil, errFallback
		}
	}
}

// readType reads an @type value and resolves it to a message struct type.
func (d *decoder) readType() (string, reflect.Type, error) {
	raw, err := d.readPlainString()
	if err != nil {
		return "", nil, err
	}
	if d.u.AnyResolver == nil {
		return defaultTypes.resolve(raw)
	}
	url := string(raw)
	m, err := d.u.AnyResolver.Resolve(url)
	if err != nil || m == nil {
		return "", nil, errFallback
	}
	t := reflect.TypeOf(m)
	if t.Kind() != reflect.Pointer || t.Elem().Kind() != reflect.Struct {
		return "", nil, errFallback
	}
	return url, t.Elem(), nil
}

type resolved struct {
	url string
	typ reflect.Type
}

// typeCache caches type URL lookups in the gogoproto registry. Keeping the URL
// string around also saves allocating it for every Any.
type typeCache struct {
	mu sync.RWMutex
	m  map[string]resolved
}

var defaultTypes = &typeCache{m: map[string]resolved{}}

func (c *typeCache) resolve(raw []byte) (string, reflect.Type, error) {
	c.mu.RLock()
	r, ok := c.m[string(raw)]
	c.mu.RUnlock()
	if ok {
		return r.url, r.typ, nil
	}
	url := string(raw)
	// same lookup as jsonpb's defaultResolveAny
	name := url
	if slash := strings.LastIndex(name, "/"); slash >= 0 {
		name = name[slash+1:]
	}
	mt := proto.MessageType(name)
	if mt == nil || mt.Kind() != reflect.Pointer || mt.Elem().Kind() != reflect.Struct {
		return "", nil, fmt.Errorf("%w: unknown message type %q", errFallback, name)
	}
	// only canonical URLs, any prefix resolves so caching those would grow forever
	if len(url) == len(name)+1 && url[0] == '/' {
		c.mu.Lock()
		c.m[url] = resolved{url: url, typ: mt.Elem()}
		c.mu.Unlock()
	}
	return url, mt.Elem(), nil
}
