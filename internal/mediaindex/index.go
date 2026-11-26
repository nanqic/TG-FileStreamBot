package mediaindex

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
)

type Message struct {
	ChannelID int64
	MessageID int
}

type Index map[string]Message

var validKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Bot API chat IDs for channels and supergroups are based on their MTProto channel IDs.
const channelIDOffset int64 = 1_000_000_000_000

func Load(path string) (Index, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	index, err := decode(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return index, nil
}

func decode(data []byte) (Index, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	index := make(Index)
	groups := make(map[int64]struct{})
	err := readObject(decoder, "video index", func(group string) error {
		chatID, err := strconv.ParseInt(group, 10, 64)
		if err != nil || chatID >= -channelIDOffset || chatID < -(1<<52)+1 || strconv.FormatInt(chatID, 10) != group {
			return fmt.Errorf("expected a Bot API channel or supergroup chat ID, got %q", group)
		}
		if _, found := groups[chatID]; found {
			return fmt.Errorf("duplicate chat ID %q", group)
		}
		groups[chatID] = struct{}{}
		channelID := -chatID - channelIDOffset

		return readObject(decoder, "chat "+group, func(key string) error {
			if !validKey.MatchString(key) {
				return fmt.Errorf("chat %s: invalid key %q", group, key)
			}
			if _, found := index[key]; found {
				return fmt.Errorf("chat %s: duplicate key %q", group, key)
			}
			var messageID int32
			if err := decoder.Decode(&messageID); err != nil || messageID <= 0 {
				return fmt.Errorf("chat %s, key %q: expected a positive Telegram message ID", group, key)
			}
			index[key] = Message{ChannelID: channelID, MessageID: int(messageID)}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("unexpected content after the video index")
	}
	return index, nil
}

func readObject(decoder *json.Decoder, name string, readValue func(string) error) error {
	start, err := decoder.Token()
	if err != nil {
		return err
	}
	if start != json.Delim('{') {
		return fmt.Errorf("%s: expected a JSON object", name)
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok {
			return fmt.Errorf("%s: expected a JSON object key", name)
		}
		if err := readValue(key); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}
