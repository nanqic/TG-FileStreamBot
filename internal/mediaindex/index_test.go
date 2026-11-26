package mediaindex

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadSharedIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "video-index.json")
	data := "\ufeff" + `{
		"-1001111111111": {"00001": 42},
		"-1002222222222": {"S0001-ld": 42}
	}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	index, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := index["00001"]; got != (Message{ChannelID: 1111111111, MessageID: 42}) {
		t.Errorf("00001 = %+v", got)
	}
	if got := index["S0001-ld"]; got != (Message{ChannelID: 2222222222, MessageID: 42}) {
		t.Errorf("S0001-ld = %+v", got)
	}
}

func TestDecodeRejectsInvalidIndex(t *testing.T) {
	for name, input := range map[string]string{
		"null":                    "null",
		"old array":               `[{"key":"00001","chat_id":-1001111111111,"message_id":42}]`,
		"duplicate group":         `{"-1001111111111":{},"-1001111111111":{}}`,
		"duplicate within group":  `{"-1001111111111":{"00001":42,"00001":43}}`,
		"duplicate across groups": `{"-1001111111111":{"00001":42},"-1002222222222":{"00001":42}}`,
		"trailing":                "{} []",
		"basic group":             `{"-123456":{"00001":42}}`,
		"invalid group contents":  `{"-1001111111111":null}`,
		"missing group close":     `{"-1001111111111":{"00001":42`,
		"zero message":            `{"-1001111111111":{"00001":0}}`,
		"unsafe key":              `{"-1001111111111":{"../00001":42}}`,
		"message type":            `{"-1001111111111":{"00001":"42"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decode([]byte(input)); err == nil {
				t.Fatal("expected an invalid index error")
			}
		})
	}
}

func TestDecodeEmptyIndex(t *testing.T) {
	index, err := decode([]byte("{}"))
	if err != nil || len(index) != 0 {
		t.Fatalf("empty index: got %v, %v", index, err)
	}
}
