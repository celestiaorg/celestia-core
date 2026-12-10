package types

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/cosmos/gogoproto/jsonpb"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
)

func TestMarshalJSON(t *testing.T) {
	b, err := json.Marshal(&ExecTxResult{Code: 1})
	assert.NoError(t, err)
	// include empty fields.
	assert.True(t, strings.Contains(string(b), "code"))
	r1 := ResponseCheckTx{
		Code:      1,
		Data:      []byte("hello"),
		GasWanted: 43,
		Events: []Event{
			{
				Type: "testEvent",
				Attributes: []EventAttribute{
					{Key: "pho", Value: "bo"},
				},
			},
		},
	}
	b, err = json.Marshal(&r1)
	assert.Nil(t, err)

	var r2 ResponseCheckTx
	err = json.Unmarshal(b, &r2)
	assert.Nil(t, err)
	assert.Equal(t, r1, r2)
}

<<<<<<< HEAD
// A client released before ResponseCheckTx had the usage field decodes it
// strictly, so the field must not appear in the JSON.
func TestResponseCheckTxJSONOmitsUsage(t *testing.T) {
=======
// A client released before ResponseCheckTx had the usage, cosigners and
// execution group fields decodes it strictly, so none of them must appear in
// the JSON.
func TestResponseCheckTxJSONOmitsMempoolFields(t *testing.T) {
>>>>>>> be81dae (fix(mempool): [high] order a signer's reaped txs by the app's execution group (#3917))
	response := ResponseCheckTx{
		Code:      0,
		GasWanted: 200000,
		GasUsed:   48840,
		Events:    []Event{},
		Priority:  5,
		Sequence:  1,
		Usage:     TxUsage{SdkGas: 48840, SdkMessages: 1},
<<<<<<< HEAD
=======
		Cosigners: []TxSigner{{Address: []byte("cosigner"), Sequence: 3}},
		// not zero, so that it would be in the JSON
		ExecutionGroup: 2,
>>>>>>> be81dae (fix(mempool): [high] order a signer's reaped txs by the app's execution group (#3917))
	}

	encoded, err := json.Marshal(&response)
	require.NoError(t, err)

	fields := make(map[string]json.RawMessage)
	require.NoError(t, json.Unmarshal(encoded, &fields))
	require.NotContains(t, fields, "usage")
<<<<<<< HEAD
=======
	require.NotContains(t, fields, "cosigners")
	require.NotContains(t, fields, "executionGroup")
	require.NotContains(t, fields, "execution_group")
>>>>>>> be81dae (fix(mempool): [high] order a signer's reaped txs by the app's execution group (#3917))

	// every field an older client knows is still there
	knownFields := []string{
		"code", "data", "log", "info", "gas_wanted", "gas_used", "events",
		"codespace", "address", "priority", "sequence",
	}
	for _, name := range knownFields {
		require.Contains(t, fields, name)
	}
	require.Len(t, fields, len(knownFields))

	// a decoder that rejects unknown fields, like the one older clients use
	strictUnmarshaller := jsonpb.Unmarshaler{AllowUnknownFields: false}
	var decoded ResponseCheckTx
	require.NoError(t, strictUnmarshaller.Unmarshal(bytes.NewReader(encoded), &decoded))

	expected := response
	expected.Usage = TxUsage{}
<<<<<<< HEAD
=======
	expected.Cosigners = nil
	expected.ExecutionGroup = 0
>>>>>>> be81dae (fix(mempool): [high] order a signer's reaped txs by the app's execution group (#3917))
	require.Equal(t, expected, decoded)
}

// A response from a newer node can carry fields this client does not know.
func TestResponseJSONAllowsUnknownFields(t *testing.T) {
	withUnknownField := []byte(`{"code":7,"field_added_later":{"value":"1"}}`)

	var checkTx ResponseCheckTx
	require.NoError(t, json.Unmarshal(withUnknownField, &checkTx))
	require.Equal(t, uint32(7), checkTx.Code)

	var execTx ExecTxResult
	require.NoError(t, json.Unmarshal(withUnknownField, &execTx))
	require.Equal(t, uint32(7), execTx.Code)

	var query ResponseQuery
	require.NoError(t, json.Unmarshal(withUnknownField, &query))
	require.Equal(t, uint32(7), query.Code)

	// a response that does carry usage still decodes
	withUsage := []byte(`{"code":0,"usage":{"sdkGas":"48840","sdkMessages":"1"}}`)
	var checkTxWithUsage ResponseCheckTx
	require.NoError(t, json.Unmarshal(withUsage, &checkTxWithUsage))
	require.Equal(t, TxUsage{SdkGas: 48840, SdkMessages: 1}, checkTxWithUsage.Usage)
}

func TestWriteReadMessageSimple(t *testing.T) {
	cases := []proto.Message{
		&RequestEcho{
			Message: "Hello",
		},
	}

	for _, c := range cases {
		buf := new(bytes.Buffer)
		err := WriteMessage(c, buf)
		assert.Nil(t, err)

		msg := new(RequestEcho)
		err = ReadMessage(buf, msg)
		assert.Nil(t, err)

		assert.True(t, proto.Equal(c, msg))
	}
}

func TestWriteReadMessage(t *testing.T) {
	cases := []proto.Message{
		&cmtproto.Header{
			Height:  4,
			ChainID: "test",
		},
		// TODO: add the rest
	}

	for _, c := range cases {
		buf := new(bytes.Buffer)
		err := WriteMessage(c, buf)
		assert.Nil(t, err)

		msg := new(cmtproto.Header)
		err = ReadMessage(buf, msg)
		assert.Nil(t, err)

		assert.True(t, proto.Equal(c, msg))
	}
}

func TestWriteReadMessage2(t *testing.T) {
	phrase := "hello-world"
	cases := []proto.Message{
		&ResponseCheckTx{
			Data:      []byte(phrase),
			Log:       phrase,
			GasWanted: 10,
			Events: []Event{
				{
					Type: "testEvent",
					Attributes: []EventAttribute{
						{Key: "abc", Value: "def"},
					},
				},
			},
<<<<<<< HEAD
=======
			Cosigners: []TxSigner{
				{Address: []byte("cosigner-1"), Sequence: 3},
				{Address: []byte("cosigner-2"), Sequence: 7},
			},
			ExecutionGroup: 2,
>>>>>>> be81dae (fix(mempool): [high] order a signer's reaped txs by the app's execution group (#3917))
		},
		// TODO: add the rest
	}

	for _, c := range cases {
		buf := new(bytes.Buffer)
		err := WriteMessage(c, buf)
		assert.Nil(t, err)

		msg := new(ResponseCheckTx)
		err = ReadMessage(buf, msg)
		assert.Nil(t, err)

		assert.True(t, proto.Equal(c, msg))
	}
}
