package fastjsonpb

import (
	"encoding"
	"encoding/base64"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cosmos/gogoproto/jsonpb"
	"github.com/cosmos/gogoproto/proto"
	"github.com/cosmos/gogoproto/types"
)

// decodeFn decodes the value at the cursor into v, which is always settable.
type decodeFn func(d *decoder, v reflect.Value) error

type fieldPlan struct {
	index int
	dec   decodeFn
	// oneof is the *wrapper type when this field is a oneof member.
	oneof reflect.Type
}

type structPlan struct {
	fields map[string]*fieldPlan
	// unsupported makes every decode of this type fall back.
	unsupported bool
}

var (
	jsonpbUnmarshalerType = reflect.TypeFor[jsonpb.JSONPBUnmarshaler]()
	jsonUnmarshalerType   = reflect.TypeFor[json.Unmarshaler]()
	textUnmarshalerType   = reflect.TypeFor[encoding.TextUnmarshaler]()
	wktType               = reflect.TypeFor[interface{ XXX_WellKnownType() string }]()
	timeType              = reflect.TypeFor[time.Time]()
	durationType          = reflect.TypeFor[time.Duration]()
	valuePtrType          = reflect.TypeFor[*types.Value]()

	plans   sync.Map // reflect.Type -> *structPlan
	buildMu sync.Mutex
)

func unsupported(*decoder, reflect.Value) error { return errFallback }

// planFor returns the cached plan for struct type t, building it on first use.
func planFor(t reflect.Type) *structPlan {
	if p, ok := plans.Load(t); ok {
		return p.(*structPlan)
	}
	buildMu.Lock()
	defer buildMu.Unlock()
	if p, ok := plans.Load(t); ok {
		return p.(*structPlan)
	}
	b := builder{building: map[reflect.Type]*structPlan{}}
	p := b.structPlan(t)
	// publish only fully built plans, recursive types point at each other
	for bt, bp := range b.building {
		plans.Store(bt, bp)
	}
	return p
}

type builder struct {
	building map[reflect.Type]*structPlan
}

func (b *builder) structPlan(t reflect.Type) *structPlan {
	if p, ok := plans.Load(t); ok {
		return p.(*structPlan)
	}
	if p, ok := b.building[t]; ok {
		return p
	}
	p := &structPlan{fields: map[string]*fieldPlan{}}
	b.building[t] = p

	pt := reflect.PointerTo(t)
	if pt.Implements(jsonpbUnmarshalerType) || pt.Implements(wktType) {
		p.unsupported = true
		return p
	}

	sprops := proto.GetProperties(t)
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if strings.HasPrefix(f.Name, "XXX_") {
			continue
		}
		prop := sprops.Prop[i]
		if prop.Required {
			p.unsupported = true
			return p
		}
		dec := unsupported
		if f.Tag.Get("protobuf_oneof") == "" {
			dec = b.valueFn(f.Type, prop)
		}
		b.addField(p, prop, &fieldPlan{index: i, dec: dec})
	}
	for _, oop := range sprops.OneofTypes {
		wrapper := oop.Type.Elem()
		dec := b.valueFn(wrapper.Field(0).Type, oop.Prop)
		b.addField(p, oop.Prop, &fieldPlan{index: oop.Field, dec: dec, oneof: oop.Type})
	}
	return p
}

// addField registers both names jsonpb accepts for a field.
func (b *builder) addField(p *structPlan, prop *proto.Properties, fp *fieldPlan) {
	if prop.OrigName == "" {
		return
	}
	p.fields[prop.OrigName] = fp
	if prop.JSONName != "" {
		p.fields[prop.JSONName] = fp
	}
}

// valueFn mirrors the branch order of jsonpb's unmarshalValue.
func (b *builder) valueFn(t reflect.Type, prop *proto.Properties) decodeFn {
	if t.Kind() == reflect.Pointer {
		if t.Implements(jsonpbUnmarshalerType) || t == valuePtrType {
			return unsupported
		}
		elem := b.valueFn(t.Elem(), prop)
		et := t.Elem()
		return func(d *decoder, v reflect.Value) error {
			if d.consumeNull() {
				return nil
			}
			p := reflect.New(et)
			if err := elem(d, p.Elem()); err != nil {
				return err
			}
			v.Set(p)
			return nil
		}
	}

	pt := reflect.PointerTo(t)
	if pt.Implements(jsonpbUnmarshalerType) {
		return unsupported
	}
	if pt.Implements(wktType) {
		if reflect.Zero(pt).Interface().(interface{ XXX_WellKnownType() string }).XXX_WellKnownType() == "Any" {
			return decodeAny
		}
		return unsupported
	}
	switch t {
	case timeType:
		return decodeTime
	case durationType:
		return unsupported
	}
	if prop != nil && prop.Enum != "" && t.Kind() == reflect.Int32 {
		// numeric input goes through json.Unmarshal in jsonpb, which would call these
		numOK := !pt.Implements(jsonUnmarshalerType) && !pt.Implements(textUnmarshalerType)
		return enumFn(proto.EnumValueMap(prop.Enum), numOK)
	}
	if prop != nil && prop.CustomType != "" && pt.Implements(jsonUnmarshalerType) {
		return decodeCustom
	}

	switch t.Kind() {
	case reflect.Struct:
		return structFn(b.structPlan(t))
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			if pt.Implements(jsonUnmarshalerType) {
				return unsupported
			}
			return decodeBytes
		}
		return sliceFn(t, b.valueFn(t.Elem(), prop))
	}

	// leaves go through json.Unmarshal in jsonpb, which honors these interfaces
	if pt.Implements(jsonUnmarshalerType) || pt.Implements(textUnmarshalerType) {
		return unsupported
	}
	switch t.Kind() {
	case reflect.String:
		return decodeString
	case reflect.Bool:
		return decodeBool
	case reflect.Int32:
		return intFn(math.MinInt32, math.MaxInt32)
	case reflect.Int64:
		return intFn(math.MinInt64, math.MaxInt64)
	case reflect.Uint32:
		return uintFn(math.MaxUint32)
	case reflect.Uint64:
		return uintFn(math.MaxUint64)
	}
	return unsupported
}

func structFn(p *structPlan) decodeFn {
	return func(d *decoder, v reflect.Value) error {
		if d.consumeNull() {
			return nil
		}
		if err := d.expect('{'); err != nil {
			return err
		}
		return p.decodeBody(d, v, false, false)
	}
}

// decodeBody decodes object members into v, with the cursor just past '{' or
// just past an Any's leading "@type" member (resumed).
func (p *structPlan) decodeBody(d *decoder, v reflect.Value, isAny, resumed bool) error {
	if p.unsupported {
		return errFallback
	}
	if err := d.enter(); err != nil {
		return err
	}
	defer d.leave()

	typeSeen := resumed
	var seen [4]uint64
	if !resumed && d.peek() == '}' {
		d.pos++
		return nil
	}
	if resumed {
		switch d.peek() {
		case '}':
			d.pos++
			return nil
		case ',':
			d.pos++
		default:
			return errFallback
		}
	}
	for {
		key, err := d.readPlainString()
		if err != nil {
			return err
		}
		if err := d.expect(':'); err != nil {
			return err
		}
		switch f := p.fields[string(key)]; {
		case isAny && string(key) == "@type":
			if typeSeen {
				return errFallback
			}
			typeSeen = true
			if err := d.skipValue(); err != nil {
				return err
			}
		case f != nil:
			if f.index >= len(seen)*64 || seen[f.index/64]&(1<<(f.index%64)) != 0 {
				return errFallback // duplicates and camel+orig pairs resolve differently in jsonpb
			}
			seen[f.index/64] |= 1 << (f.index % 64)
			if err := f.decode(d, v.Field(f.index)); err != nil {
				return err
			}
		case d.u.AllowUnknownFields:
			if err := d.skipValue(); err != nil {
				return err
			}
		default:
			return errFallback
		}
		switch d.peek() {
		case ',':
			d.pos++
		case '}':
			d.pos++
			if isAny && !typeSeen {
				return errFallback
			}
			return nil
		default:
			return errFallback
		}
	}
}

func (f *fieldPlan) decode(d *decoder, target reflect.Value) error {
	if f.oneof == nil {
		return f.dec(d, target)
	}
	if d.peek() == 'n' {
		return errFallback // jsonpb sets an empty wrapper here
	}
	w := reflect.New(f.oneof.Elem())
	if err := f.dec(d, w.Elem().Field(0)); err != nil {
		return err
	}
	target.Set(w)
	return nil
}

func sliceFn(t reflect.Type, elem decodeFn) decodeFn {
	return func(d *decoder, v reflect.Value) error {
		if d.consumeNull() {
			return nil
		}
		if err := d.expect('['); err != nil {
			return err
		}
		if err := d.enter(); err != nil {
			return err
		}
		defer d.leave()
		if d.peek() == ']' {
			d.pos++
			v.Set(reflect.MakeSlice(t, 0, 0))
			return nil
		}
		v.Set(reflect.MakeSlice(t, 0, 4))
		for {
			n := v.Len()
			if n == v.Cap() {
				grown := reflect.MakeSlice(t, n, 2*n)
				reflect.Copy(grown, v)
				v.Set(grown)
			}
			v.SetLen(n + 1)
			if err := elem(d, v.Index(n)); err != nil {
				return err
			}
			switch d.peek() {
			case ',':
				d.pos++
			case ']':
				d.pos++
				return nil
			default:
				return errFallback
			}
		}
	}
}

func decodeString(d *decoder, v reflect.Value) error {
	if d.consumeNull() {
		return nil
	}
	raw, esc, high, err := d.readString()
	if err != nil {
		return err
	}
	if esc || (high && !utf8.Valid(raw)) {
		// rare, let encoding/json unescape so the result matches exactly
		var s string
		if err := json.Unmarshal(d.buf[d.pos-len(raw)-2:d.pos], &s); err != nil {
			return errFallback
		}
		v.SetString(s)
		return nil
	}
	v.SetString(string(raw))
	return nil
}

func decodeBool(d *decoder, v reflect.Value) error {
	switch {
	case d.consumeNull():
	case d.consumeLiteral("true"):
		v.SetBool(true)
	case d.consumeLiteral("false"):
		v.SetBool(false)
	default:
		return errFallback
	}
	return nil
}

// numbers may be quoted, jsonpb strips one pair of quotes then parses the inside
func (d *decoder) readInt() (neg bool, n uint64, err error) {
	quoted := d.peek() == '"'
	if quoted {
		d.pos++
	}
	neg, n, err = d.parseInt()
	if err != nil {
		return false, 0, err
	}
	if quoted {
		if d.pos >= len(d.buf) || d.buf[d.pos] != '"' {
			return false, 0, errFallback
		}
		d.pos++
	}
	return neg, n, nil
}

func intFn(lo, hi int64) decodeFn {
	return func(d *decoder, v reflect.Value) error {
		if d.consumeNull() {
			return nil
		}
		neg, n, err := d.readInt()
		if err != nil {
			return err
		}
		var x int64
		switch {
		case !neg && n <= uint64(hi):
			x = int64(n)
		case neg && n <= uint64(-(lo+1))+1:
			x = -int64(n-1) - 1
		default:
			return errFallback
		}
		v.SetInt(x)
		return nil
	}
}

func uintFn(hi uint64) decodeFn {
	return func(d *decoder, v reflect.Value) error {
		if d.consumeNull() {
			return nil
		}
		neg, n, err := d.readInt()
		if err != nil || neg || n > hi {
			return errFallback
		}
		v.SetUint(n)
		return nil
	}
}

func enumFn(values map[string]int32, numOK bool) decodeFn {
	num := intFn(math.MinInt32, math.MaxInt32)
	return func(d *decoder, v reflect.Value) error {
		if d.peek() != '"' {
			if !numOK {
				return errFallback
			}
			return num(d, v)
		}
		// jsonpb looks up the raw bytes between the quotes
		raw, _, _, err := d.readString()
		if err != nil {
			return err
		}
		n, ok := values[string(raw)]
		if !ok {
			return errFallback
		}
		v.SetInt(int64(n))
		return nil
	}
}

func decodeBytes(d *decoder, v reflect.Value) error {
	if d.consumeNull() {
		return nil
	}
	raw, err := d.readPlainString()
	if err != nil {
		return err
	}
	out := make([]byte, base64.StdEncoding.DecodedLen(len(raw)))
	n, err := base64.StdEncoding.Decode(out, raw)
	if err != nil {
		return errFallback
	}
	v.SetBytes(out[:n])
	return nil
}

func decodeCustom(d *decoder, v reflect.Value) error {
	if d.peek() == 'n' {
		return errFallback
	}
	raw, err := d.rawValue()
	if err != nil {
		return err
	}
	// copy so custom types can keep the slice, like with jsonpb
	if err := v.Addr().Interface().(json.Unmarshaler).UnmarshalJSON(append([]byte(nil), raw...)); err != nil {
		return errFallback
	}
	return nil
}

func decodeTime(d *decoder, v reflect.Value) error {
	raw, err := d.readPlainString()
	if err != nil {
		return err
	}
	t, err := time.Parse(time.RFC3339Nano, string(raw))
	if err != nil {
		return errFallback
	}
	// same range checks and UTC normalization as jsonpb
	tt, err := types.TimestampFromProto(&types.Timestamp{Seconds: t.Unix(), Nanos: int32(t.Nanosecond())})
	if err != nil {
		return errFallback
	}
	v.Set(reflect.ValueOf(tt))
	return nil
}
