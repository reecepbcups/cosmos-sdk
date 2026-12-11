package fastjsonpb_test

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/cosmos/gogoproto/jsonpb"
	"github.com/cosmos/gogoproto/proto"

	"github.com/cosmos/cosmos-sdk/codec/fastjsonpb"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
)

// BenchmarkUnmarshal decodes a 5 msg tx the way the gRPC gateway does for
// /cosmos/tx/v1beta1/simulate, plus the POST /cosmos/tx/v1beta1/txs body.
func BenchmarkUnmarshal(b *testing.B) {
	tx := testTx(b, 5)
	txBz, err := proto.Marshal(tx)
	if err != nil {
		b.Fatal(err)
	}
	inputs := []struct {
		name   string
		bz     []byte
		newMsg func() proto.Message
	}{
		{"simulate_5msgs", []byte(marshalJSON(b, &txtypes.SimulateRequest{Tx: tx})), func() proto.Message { return &txtypes.SimulateRequest{} }},
		{"broadcast", []byte(marshalJSON(b, &txtypes.BroadcastTxRequest{TxBytes: txBz, Mode: txtypes.BroadcastMode_BROADCAST_MODE_SYNC})), func() proto.Message { return &txtypes.BroadcastTxRequest{} }},
	}
	for _, in := range inputs {
		b.Run(in.name+"/jsonpb", func(b *testing.B) {
			b.SetBytes(int64(len(in.bz)))
			b.ReportAllocs()
			ju := &jsonpb.Unmarshaler{AllowUnknownFields: true}
			for b.Loop() {
				if err := ju.Unmarshal(bytes.NewReader(in.bz), in.newMsg()); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(in.name+"/fast", func(b *testing.B) {
			b.SetBytes(int64(len(in.bz)))
			b.ReportAllocs()
			u := &fastjsonpb.Unmarshaler{AllowUnknownFields: true}
			for b.Loop() {
				if !u.TryUnmarshal(in.bz, in.newMsg()) {
					b.Fatal("fell back")
				}
			}
		})
		// gateway path: read one value off the body stream, then decode
		b.Run(in.name+"/fast_stream", func(b *testing.B) {
			b.SetBytes(int64(len(in.bz)))
			b.ReportAllocs()
			u := &fastjsonpb.Unmarshaler{AllowUnknownFields: true}
			for b.Loop() {
				var raw json.RawMessage
				if err := json.NewDecoder(bytes.NewReader(in.bz)).Decode(&raw); err != nil {
					b.Fatal(err)
				}
				if err := u.Unmarshal(raw, in.newMsg()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
