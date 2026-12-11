package api_test

import (
	"bytes"
	"io"
	"testing"

	gateway "github.com/cosmos/gogogateway"
	"github.com/grpc-ecosystem/grpc-gateway/runtime"
	"github.com/stretchr/testify/require"

	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/server/api"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	signingtypes "github.com/cosmos/cosmos-sdk/types/tx/signing"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
)

func newJSONPb() *gateway.JSONPb {
	return &gateway.JSONPb{EmitDefaults: true, OrigName: true}
}

func simulateBody(t testing.TB, nMsgs int) []byte {
	t.Helper()
	const addr = "cosmos1v0z7wr0r9rksnn3u5r0denmwcz9uasn3cgfu54"
	coins := sdk.NewCoins(sdk.NewInt64Coin("stake", 10), sdk.NewInt64Coin("uatom", 20), sdk.NewInt64Coin("ufoo", 30))
	var msgs []*codectypes.Any
	for range nMsgs {
		a, err := codectypes.NewAnyWithValue(&banktypes.MsgSend{FromAddress: addr, ToAddress: addr, Amount: coins})
		require.NoError(t, err)
		msgs = append(msgs, a)
	}
	pk, err := codectypes.NewAnyWithValue(secp256k1.GenPrivKeyFromSecret([]byte("x")).PubKey())
	require.NoError(t, err)
	tx := &txtypes.Tx{
		Body: &txtypes.TxBody{Messages: msgs},
		AuthInfo: &txtypes.AuthInfo{
			SignerInfos: []*txtypes.SignerInfo{{
				PublicKey: pk,
				ModeInfo:  &txtypes.ModeInfo{Sum: &txtypes.ModeInfo_Single_{Single: &txtypes.ModeInfo_Single{Mode: signingtypes.SignMode_SIGN_MODE_DIRECT}}},
			}},
			Fee: &txtypes.Fee{Amount: sdk.NewCoins(sdk.NewInt64Coin("stake", 5000)), GasLimit: 200000},
		},
		Signatures: [][]byte{make([]byte, 64)},
	}
	bz, err := newJSONPb().Marshal(&txtypes.SimulateRequest{Tx: tx})
	require.NoError(t, err)
	return bz
}

func decodeWith(m runtime.Marshaler, body []byte, v any) error {
	return m.NewDecoder(bytes.NewReader(body)).Decode(v)
}

func TestGatewayMarshalerMatchesGogogateway(t *testing.T) {
	old := newJSONPb()
	fast := api.NewGatewayMarshaler(newJSONPb())

	tests := []struct {
		name string
		body []byte
		v    func() any
	}{
		{"simulate", simulateBody(t, 3), func() any { return &txtypes.SimulateRequest{} }},
		{"unknown fields", []byte(`{"tx_bytes":"AAEC","nope":{"a":[1]}}`), func() any { return &txtypes.BroadcastTxRequest{} }},
		{"syntax error", []byte(`{"tx_bytes":`), func() any { return &txtypes.BroadcastTxRequest{} }},
		{"bad value", []byte(`{"mode":"NOPE"}`), func() any { return &txtypes.BroadcastTxRequest{} }},
		{"empty body", nil, func() any { return &txtypes.BroadcastTxRequest{} }},
		{"whitespace body", []byte(" \n"), func() any { return &txtypes.BroadcastTxRequest{} }},
		{"two values", []byte(`{"tx_bytes":"AAEC"} {"mode":1}`), func() any { return &txtypes.BroadcastTxRequest{} }},
		{"body field", []byte(`{"memo":"hi"}`), func() any { var b *txtypes.TxBody; return &b }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			want, got := tc.v(), tc.v()
			wantErr := decodeWith(old, tc.body, want)
			gotErr := decodeWith(fast, tc.body, got)
			if wantErr != nil {
				require.EqualError(t, gotErr, wantErr.Error())
				return
			}
			require.NoError(t, gotErr)
			require.Equal(t, want, got)

			wantErr = old.Unmarshal(tc.body, want)
			gotErr = fast.Unmarshal(tc.body, got)
			if wantErr != nil {
				require.EqualError(t, gotErr, wantErr.Error())
				return
			}
			require.NoError(t, gotErr)
		})
	}
}

func TestGatewayDecoderStream(t *testing.T) {
	// a second Decode after a fast decode sees EOF, same as gogogateway
	for _, m := range []runtime.Marshaler{newJSONPb(), api.NewGatewayMarshaler(newJSONPb())} {
		dec := m.NewDecoder(bytes.NewReader([]byte(`{"tx_bytes":"AAEC"}`)))
		require.NoError(t, dec.Decode(&txtypes.BroadcastTxRequest{}))
		require.ErrorIs(t, dec.Decode(&txtypes.BroadcastTxRequest{}), io.EOF)
	}
}

// BenchmarkGatewayDecode decodes a 5 msg /cosmos/tx/v1beta1/simulate body the way
// grpc-gateway does, through Marshaler.NewDecoder.
func BenchmarkGatewayDecode(b *testing.B) {
	body := simulateBody(b, 5)
	for _, bc := range []struct {
		name string
		m    runtime.Marshaler
	}{
		{"gogogateway", newJSONPb()},
		{"fastjsonpb", api.NewGatewayMarshaler(newJSONPb())},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for b.Loop() {
				if err := decodeWith(bc.m, body, &txtypes.SimulateRequest{}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
