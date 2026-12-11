package fastjsonpb

import "unicode/utf8"

// decoder walks the input once. Any input it isn't sure about returns errFallback,
// so it only needs to accept a strict subset of what jsonpb accepts.
type decoder struct {
	buf   []byte
	pos   int
	depth int
	u     *Unmarshaler
}

func (d *decoder) ws() {
	for d.pos < len(d.buf) {
		switch d.buf[d.pos] {
		case ' ', '\n', '\t', '\r':
			d.pos++
		default:
			return
		}
	}
}

// peek returns the next non whitespace byte, or 0 at the end.
func (d *decoder) peek() byte {
	d.ws()
	if d.pos >= len(d.buf) {
		return 0
	}
	return d.buf[d.pos]
}

func (d *decoder) expect(c byte) error {
	if d.peek() != c {
		return errFallback
	}
	d.pos++
	return nil
}

func (d *decoder) consumeLiteral(lit string) bool {
	if d.peek() != lit[0] || len(d.buf)-d.pos < len(lit) || string(d.buf[d.pos:d.pos+len(lit)]) != lit {
		return false
	}
	d.pos += len(lit)
	return true
}

func (d *decoder) consumeNull() bool { return d.consumeLiteral("null") }

func (d *decoder) enter() error {
	d.depth++
	if d.depth > maxDepth {
		return errFallback
	}
	return nil
}

func (d *decoder) leave() { d.depth-- }

// readString reads a JSON string and returns its raw content between the quotes.
// esc reports escapes, high reports bytes >= 0x80.
func (d *decoder) readString() (raw []byte, esc, high bool, err error) {
	if d.peek() != '"' {
		return nil, false, false, errFallback
	}
	start := d.pos + 1
	for i := start; i < len(d.buf); i++ {
		c := d.buf[i]
		switch {
		case c == '"':
			d.pos = i + 1
			return d.buf[start:i], esc, high, nil
		case c == '\\':
			esc = true
			i++
			if i >= len(d.buf) {
				return nil, false, false, errFallback
			}
			switch d.buf[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				if i+4 >= len(d.buf) || !isHex(d.buf[i+1]) || !isHex(d.buf[i+2]) || !isHex(d.buf[i+3]) || !isHex(d.buf[i+4]) {
					return nil, false, false, errFallback
				}
				i += 4
			default:
				return nil, false, false, errFallback
			}
		case c < 0x20:
			return nil, false, false, errFallback
		case c >= 0x80:
			high = true
		}
	}
	return nil, false, false, errFallback
}

// readPlainString returns the string content only when it needs no unescaping
// and is valid UTF-8, so the bytes are exactly what encoding/json would produce.
func (d *decoder) readPlainString() ([]byte, error) {
	raw, esc, high, err := d.readString()
	if err != nil || esc || (high && !utf8.Valid(raw)) {
		return nil, errFallback
	}
	return raw, nil
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// skipNumber validates the JSON number grammar.
func (d *decoder) skipNumber() error {
	i := d.pos
	if i < len(d.buf) && d.buf[i] == '-' {
		i++
	}
	switch {
	case i < len(d.buf) && d.buf[i] == '0':
		i++
	case i < len(d.buf) && d.buf[i] >= '1' && d.buf[i] <= '9':
		for i < len(d.buf) && isDigit(d.buf[i]) {
			i++
		}
	default:
		return errFallback
	}
	if i < len(d.buf) && d.buf[i] == '.' {
		i++
		if i >= len(d.buf) || !isDigit(d.buf[i]) {
			return errFallback
		}
		for i < len(d.buf) && isDigit(d.buf[i]) {
			i++
		}
	}
	if i < len(d.buf) && (d.buf[i] == 'e' || d.buf[i] == 'E') {
		i++
		if i < len(d.buf) && (d.buf[i] == '+' || d.buf[i] == '-') {
			i++
		}
		if i >= len(d.buf) || !isDigit(d.buf[i]) {
			return errFallback
		}
		for i < len(d.buf) && isDigit(d.buf[i]) {
			i++
		}
	}
	d.pos = i
	return nil
}

// skipValue validates and skips any JSON value.
func (d *decoder) skipValue() error {
	switch d.peek() {
	case '"':
		_, _, _, err := d.readString()
		return err
	case '{':
		return d.skipContainer('}')
	case '[':
		return d.skipContainer(']')
	case 't':
		return d.literal("true")
	case 'f':
		return d.literal("false")
	case 'n':
		return d.literal("null")
	default:
		return d.skipNumber()
	}
}

func (d *decoder) literal(lit string) error {
	if !d.consumeLiteral(lit) {
		return errFallback
	}
	return nil
}

func (d *decoder) skipContainer(end byte) error {
	if err := d.enter(); err != nil {
		return err
	}
	defer d.leave()
	d.pos++
	if d.peek() == end {
		d.pos++
		return nil
	}
	for {
		if end == '}' {
			if _, _, _, err := d.readString(); err != nil {
				return err
			}
			if err := d.expect(':'); err != nil {
				return err
			}
		}
		if err := d.skipValue(); err != nil {
			return err
		}
		switch d.peek() {
		case ',':
			d.pos++
			if end == '}' && d.peek() != '"' {
				return errFallback
			}
		case end:
			d.pos++
			return nil
		default:
			return errFallback
		}
	}
}

// rawValue skips a value and returns its bytes.
func (d *decoder) rawValue() ([]byte, error) {
	d.ws()
	start := d.pos
	if err := d.skipValue(); err != nil {
		return nil, err
	}
	return d.buf[start:d.pos], nil
}

// parseUint parses a JSON integer (no fraction or exponent) at the cursor.
func (d *decoder) parseInt() (neg bool, n uint64, err error) {
	i := d.pos
	if i < len(d.buf) && d.buf[i] == '-' {
		neg = true
		i++
	}
	if i >= len(d.buf) || !isDigit(d.buf[i]) {
		return false, 0, errFallback
	}
	if d.buf[i] == '0' {
		i++
	} else {
		for i < len(d.buf) && isDigit(d.buf[i]) {
			c := uint64(d.buf[i] - '0')
			if n > (^uint64(0)-c)/10 {
				return false, 0, errFallback
			}
			n = n*10 + c
			i++
		}
	}
	if i < len(d.buf) && (d.buf[i] == '.' || d.buf[i] == 'e' || d.buf[i] == 'E') {
		return false, 0, errFallback
	}
	d.pos = i
	return neg, n, nil
}
