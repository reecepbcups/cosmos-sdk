package api

import (
	"bytes"
	"encoding/json"
	"io"

	gateway "github.com/cosmos/gogogateway"
	gogoproto "github.com/cosmos/gogoproto/proto"
	"github.com/grpc-ecosystem/grpc-gateway/runtime"

	"github.com/cosmos/cosmos-sdk/codec/fastjsonpb"
)

// gatewayMarshaler is gogogateway's JSONPb with request bodies decoded by
// fastjsonpb. Encoding is unchanged.
type gatewayMarshaler struct {
	*gateway.JSONPb
	// fast matches gogogateway's decoding, which allows unknown fields.
	fast *fastjsonpb.Unmarshaler
}

func newGatewayMarshaler(m *gateway.JSONPb) *gatewayMarshaler {
	return &gatewayMarshaler{JSONPb: m, fast: &fastjsonpb.Unmarshaler{AllowUnknownFields: true}}
}

// Unmarshal decodes data into v.
func (m *gatewayMarshaler) Unmarshal(data []byte, v any) error {
	if msg, ok := v.(gogoproto.Message); ok {
		return m.fast.Unmarshal(data, msg)
	}
	return m.JSONPb.Unmarshal(data, v)
}

// NewDecoder returns a decoder reading JSON values from r.
func (m *gatewayMarshaler) NewDecoder(r io.Reader) runtime.Decoder {
	return &gatewayDecoder{m: m, r: r}
}

// gatewayDecoder reads the body once for the fast path. If that can't take it,
// it switches to a json.Decoder over the same bytes, like gogogateway uses.
type gatewayDecoder struct {
	m   *gatewayMarshaler
	r   io.Reader
	dec *json.Decoder
}

// Decode decodes the next JSON value into v.
func (d *gatewayDecoder) Decode(v any) error {
	if d.dec == nil {
		msg, ok := v.(gogoproto.Message)
		if !ok {
			d.dec = json.NewDecoder(d.r)
			return d.decodeNext(v)
		}
		body, err := io.ReadAll(d.r)
		if err != nil {
			return err
		}
		d.dec = json.NewDecoder(bytes.NewReader(body))
		if len(bytes.TrimSpace(body)) > 0 && d.m.fast.TryUnmarshal(body, msg) {
			// the whole body was one value, later reads see EOF like json.Decoder would
			d.dec = json.NewDecoder(bytes.NewReader(nil))
			return nil
		}
	}
	return d.decodeNext(v)
}

// decodeNext reads one value off the stream and decodes it with gogogateway.
func (d *gatewayDecoder) decodeNext(v any) error {
	var raw json.RawMessage
	if err := d.dec.Decode(&raw); err != nil {
		return err
	}
	return d.m.JSONPb.Unmarshal(raw, v)
}
