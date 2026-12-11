package fastjsonpb_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/jsonpb"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/cosmos/cosmos-sdk/codec/fastjsonpb"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/multisig"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	signingtypes "github.com/cosmos/cosmos-sdk/types/tx/signing"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
)

const testAddr = "cosmos1v0z7wr0r9rksnn3u5r0denmwcz9uasn3cgfu54"

func mustAny(t testing.TB, m proto.Message) *codectypes.Any {
	t.Helper()
	a, err := codectypes.NewAnyWithValue(m)
	require.NoError(t, err)
	return &codectypes.Any{TypeUrl: a.TypeUrl, Value: a.Value}
}

// testTx builds a tx with n bank sends, like a client would post to the gateway.
func testTx(t testing.TB, n int) *txtypes.Tx {
	t.Helper()
	coins := sdk.NewCoins(
		sdk.NewInt64Coin("ibc/0000000000000000000000000000000000000000000000000000000000000000", 1000000),
		sdk.NewInt64Coin("ibc/0000000000000000000000000000000000000000000000000000000000000001", 1000001),
		sdk.NewInt64Coin("ibc/0000000000000000000000000000000000000000000000000000000000000002", 1000002),
	)
	var msgs []*codectypes.Any
	for range n {
		msgs = append(msgs, mustAny(t, &banktypes.MsgSend{FromAddress: testAddr, ToAddress: testAddr, Amount: coins}))
	}
	pk := secp256k1.GenPrivKeyFromSecret([]byte("fastjsonpb")).PubKey()
	return &txtypes.Tx{
		Body: &txtypes.TxBody{Messages: msgs, Memo: "hello"},
		AuthInfo: &txtypes.AuthInfo{
			SignerInfos: []*txtypes.SignerInfo{{
				PublicKey: mustAny(t, pk),
				ModeInfo:  &txtypes.ModeInfo{Sum: &txtypes.ModeInfo_Single_{Single: &txtypes.ModeInfo_Single{Mode: signingtypes.SignMode_SIGN_MODE_DIRECT}}},
				Sequence:  7,
			}},
			Fee: &txtypes.Fee{Amount: sdk.NewCoins(sdk.NewInt64Coin("stake", 5000)), GasLimit: 200000},
		},
		Signatures: [][]byte{make([]byte, 64)},
	}
}

func marshalJSON(t testing.TB, m proto.Message) string {
	t.Helper()
	s, err := (&jsonpb.Marshaler{OrigName: true, EmitDefaults: true}).MarshalToString(m)
	require.NoError(t, err)
	return s
}

func multisigTx(t testing.TB) string {
	t.Helper()
	tx := testTx(t, 1)
	pk := secp256k1.GenPrivKeyFromSecret([]byte("a")).PubKey()
	ms := multisig.NewLegacyAminoPubKey(1, []cryptotypes.PubKey{pk})
	tx.AuthInfo.SignerInfos[0].PublicKey = mustAny(t, ms)
	tx.AuthInfo.SignerInfos[0].ModeInfo = &txtypes.ModeInfo{Sum: &txtypes.ModeInfo_Multi_{Multi: &txtypes.ModeInfo_Multi{
		Bitarray:  nil,
		ModeInfos: []*txtypes.ModeInfo{{Sum: &txtypes.ModeInfo_Single_{Single: &txtypes.ModeInfo_Single{Mode: 127}}}},
	}}}
	return marshalJSON(t, &txtypes.SimulateRequest{Tx: tx})
}

// diff decodes in with jsonpb and the fast path and requires the same outcome.
// It returns whether the fast path handled the input itself.
func diff(t *testing.T, newMsg func() proto.Message, in string, allowUnknown bool) bool {
	t.Helper()
	want := newMsg()
	wantErr := (&jsonpb.Unmarshaler{AllowUnknownFields: allowUnknown}).Unmarshal(strings.NewReader(in), want)

	u := &fastjsonpb.Unmarshaler{AllowUnknownFields: allowUnknown}
	got := newMsg()
	fast := u.TryUnmarshal([]byte(in), got)
	if fast {
		require.NoError(t, wantErr, "fast path accepted input jsonpb rejects")
		require.Equal(t, want, got)
		require.Equal(t, safeMarshal(want), safeMarshal(got))
		return true
	}
	require.True(t, reflectZero(got), "failed fast path must leave msg untouched")

	got = newMsg()
	gotErr := u.Unmarshal([]byte(in), got)
	if wantErr != nil {
		require.EqualError(t, gotErr, wantErr.Error())
		return false
	}
	require.NoError(t, gotErr)
	require.Equal(t, want, got)
	return false
}

// safeMarshal returns nil when gogo can't marshal, like a repeated field holding nil.
func safeMarshal(m proto.Message) (bz []byte) {
	defer func() {
		if recover() != nil {
			bz = nil
		}
	}()
	bz, _ = proto.Marshal(m)
	return bz
}

func reflectZero(m proto.Message) bool { return reflect.ValueOf(m).Elem().IsZero() }

func TestUnmarshalMatchesJSONPB(t *testing.T) {
	sim := func() proto.Message { return &txtypes.SimulateRequest{} }
	send := func() proto.Message { return &banktypes.MsgSend{} }
	body := func() proto.Message { return &txtypes.TxBody{} }
	bcast := func() proto.Message { return &txtypes.BroadcastTxRequest{} }

	txJSON := marshalJSON(t, &txtypes.SimulateRequest{Tx: testTx(t, 5)})
	const msgSend = `"@type":"/cosmos.bank.v1beta1.MsgSend","from_address":"` + testAddr + `","to_address":"` + testAddr + `","amount":[{"denom":"stake","amount":"10"}]`

	tests := []struct {
		name         string
		newMsg       func() proto.Message
		in           string
		allowUnknown bool
		fast         bool
	}{
		{"full tx", sim, txJSON, true, true},
		{"full tx strict", sim, txJSON, false, true},
		{"multisig nested any and multi oneof", sim, multisigTx(t), true, true},
		{"broadcast body", bcast, `{"tx_bytes":"AAEC","mode":"BROADCAST_MODE_SYNC"}`, true, true},
		{"enum as number", bcast, `{"tx_bytes":"AAEC","mode":2}`, true, true},
		{"enum unknown name", bcast, `{"mode":"NOPE"}`, true, false},
		{"camel names", send, `{"fromAddress":"a","toAddress":"b","amount":[]}`, true, true},
		{"orig and camel both", send, `{"from_address":"a","fromAddress":"b"}`, true, false},
		{"duplicate key", send, `{"from_address":"a","from_address":"b"}`, true, false},
		{"unknown field allowed", send, `{"x":{"y":[1,2,{"z":null}]},"from_address":"a"}`, true, true},
		{"unknown field rejected", send, `{"x":1}`, false, false},
		{"nulls", body, `{"messages":null,"memo":null,"timeout_height":null,"timeout_timestamp":null}`, true, true},
		{"null message", sim, `null`, true, true},
		{"null tx", sim, `{"tx":null}`, true, true},
		{"numbers quoted and bare", body, `{"timeout_height":"12","unordered":true}`, true, true},
		{"number bare", body, `{"timeout_height":12}`, true, true},
		{"uint overflow", body, `{"timeout_height":"18446744073709551616"}`, true, false},
		{"uint negative", body, `{"timeout_height":-1}`, true, false},
		{"number fraction", body, `{"timeout_height":1.5}`, true, false},
		{"number leading zero", body, `{"timeout_height":"01"}`, true, false},
		{"bool quoted", body, `{"unordered":"true"}`, true, false},
		{"string escapes", body, `{"memo":"a\nbé\"\\\/"}`, true, true},
		{"invalid utf8", body, "{\"memo\":\"a\xffb\"}", true, true},
		{"timestamp", body, `{"timeout_timestamp":"2025-06-01T10:00:00.5+02:00"}`, true, true},
		{"timestamp bad", body, `{"timeout_timestamp":"yesterday"}`, true, false},
		{"any type not first", body, `{"messages":[{"from_address":"a","@type":"/cosmos.bank.v1beta1.MsgSend","amount":[]}]}`, true, true},
		{"any type first", body, `{"messages":[{` + msgSend + `}]}`, true, true},
		{"any url prefix", body, `{"messages":[{"@type":"example.com/cosmos.bank.v1beta1.MsgSend"}]}`, true, true},
		{"any empty", body, `{"messages":[{"@type":"/cosmos.bank.v1beta1.MsgSend"}]}`, true, true},
		{"any missing type", body, `{"messages":[{"from_address":"a"}]}`, true, false},
		{"any unknown type", body, `{"messages":[{"@type":"/nope.Msg"}]}`, true, false},
		{"any duplicate type", body, `{"messages":[{"@type":"/cosmos.bank.v1beta1.MsgSend","@type":"/cosmos.bank.v1beta1.MsgSend"}]}`, true, false},
		{"any null", body, `{"messages":[null]}`, true, true},
		{"empty arrays", sim, `{"tx":{"body":{"messages":[]},"signatures":[]}}`, true, true},
		{"bytes", sim, `{"tx":{"signatures":["AAEC",""]}}`, true, true},
		{"bytes bad base64", sim, `{"tx":{"signatures":["!!"]}}`, true, false},
		{"int amount not string", send, `{"amount":[{"denom":"a","amount":5}]}`, true, false},
		{"int amount bad", send, `{"amount":[{"denom":"a","amount":"x"}]}`, true, false},
		{"int amount null", send, `{"amount":[{"denom":"a","amount":null}]}`, true, false},
		{"oneof null", sim, `{"tx":{"auth_info":{"signer_infos":[{"mode_info":{"single":null}}]}}}`, true, false},
		{"trailing data", send, `{"from_address":"a"} x`, true, false},
		{"trailing comma", send, `{"from_address":"a",}`, true, false},
		{"truncated", send, `{"from_address":"a"`, true, false},
		{"empty", send, ``, true, false},
		{"wrong type", send, `{"from_address":1}`, true, false},
		{"whitespace", send, " \n{ \"from_address\" : \"a\" ,\t\"amount\" : [ ] } \n", true, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.fast, diff(t, tc.newMsg, tc.in, tc.allowUnknown), "fast path taken")
		})
	}
}

func TestUnmarshalNonZeroFallsBack(t *testing.T) {
	m := &banktypes.MsgSend{FromAddress: "keep"}
	require.NoError(t, (&fastjsonpb.Unmarshaler{}).Unmarshal([]byte(`{"to_address":"b"}`), m))
	require.Equal(t, "keep", m.FromAddress)
	require.Equal(t, "b", m.ToAddress)
}

func TestTimestampUTC(t *testing.T) {
	var b txtypes.TxBody
	require.NoError(t, (&fastjsonpb.Unmarshaler{}).Unmarshal([]byte(`{"timeout_timestamp":"2025-06-01T10:00:00+02:00"}`), &b))
	require.Equal(t, time.UTC, b.TimeoutTimestamp.Location())
}

func FuzzUnmarshalMatchesJSONPB(f *testing.F) {
	f.Add(marshalJSON(f, &txtypes.SimulateRequest{Tx: testTx(f, 2)}))
	f.Add(multisigTx(f))
	f.Add(`{"messages":[{"from_address":"a","@type":"/cosmos.bank.v1beta1.MsgSend"}],"timeout_height":"1"}`)
	f.Add(`{"tx_bytes":"AAEC","mode":"BROADCAST_MODE_SYNC"}`)
	f.Fuzz(func(t *testing.T, in string) {
		for _, newMsg := range []func() proto.Message{
			func() proto.Message { return &txtypes.SimulateRequest{} },
			func() proto.Message { return &txtypes.TxBody{} },
		} {
			want := newMsg()
			wantErr := (&jsonpb.Unmarshaler{AllowUnknownFields: true}).Unmarshal(strings.NewReader(in), want)
			got := newMsg()
			if (&fastjsonpb.Unmarshaler{AllowUnknownFields: true}).TryUnmarshal([]byte(in), got) {
				require.NoError(t, wantErr, "fast path accepted input jsonpb rejects")
				require.Equal(t, safeMarshal(want), safeMarshal(got))
			}
		}
	})
}
