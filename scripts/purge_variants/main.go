package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/celestix/gotgproto"
	"github.com/celestix/gotgproto/sessionMaker"
	"github.com/gotd/td/tg"
	"github.com/joho/godotenv"
)

const channelIDOffset int64 = 1_000_000_000_000

var floodWaitRe = regexp.MustCompile(`FLOOD_WAIT_(\d+)`)

var fatalErrors = []string{
	"MESSAGE_DELETE_FORBIDDEN",
	"CHAT_ADMIN_REQUIRED",
	"CHANNEL_PRIVATE",
	"AUTH_KEY_UNREGISTERED",
}

type targetEntry struct {
	Key   string
	MsgID int
}

func parseChannelID(chatIDStr string) (int64, error) {
	chatID, err := strconv.ParseInt(strings.TrimSpace(chatIDStr), 10, 64)
	if err != nil || chatID >= -channelIDOffset {
		return 0, fmt.Errorf("expected Bot API supergroup/channel chat_id (-100...), got %q", chatIDStr)
	}
	return -chatID - channelIDOffset, nil
}

func resolveChannelFromDialogs(ctx context.Context, client *gotgproto.Client, chID int64) (*tg.InputChannel, error) {
	offsetDate := 0
	offsetID := 0
	var offsetPeer tg.InputPeerClass = &tg.InputPeerEmpty{}

	for page := 0; page < 20; page++ {
		res, err := client.API().MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{
			OffsetDate: offsetDate,
			OffsetID:   offsetID,
			OffsetPeer: offsetPeer,
			Limit:      100,
		})
		if err != nil {
			return nil, fmt.Errorf("MessagesGetDialogs page %d failed: %w", page+1, err)
		}

		var chats []tg.ChatClass
		var users []tg.UserClass
		var dialogs []tg.DialogClass
		var messages []tg.MessageClass
		isSlice := false

		switch d := res.(type) {
		case *tg.MessagesDialogs:
			chats = d.Chats
			users = d.Users
			dialogs = d.Dialogs
			messages = d.Messages
		case *tg.MessagesDialogsSlice:
			chats = d.Chats
			users = d.Users
			dialogs = d.Dialogs
			messages = d.Messages
			isSlice = true
		default:
			return nil, fmt.Errorf("unexpected dialogs type %T", res)
		}

		for _, c := range chats {
			if ch, ok := c.(*tg.Channel); ok && ch.ID == chID {
				return ch.AsInput(), nil
			}
		}

		if !isSlice || len(dialogs) == 0 || len(messages) == 0 {
			break
		}

		lastDialog, ok := dialogs[len(dialogs)-1].(*tg.Dialog)
		if !ok {
			break
		}
		lastPeer := lastDialog.Peer
		offsetID = lastDialog.TopMessage

		var nextOffsetPeer tg.InputPeerClass
		switch p := lastPeer.(type) {
		case *tg.PeerUser:
			for _, u := range users {
				if usr, ok := u.(*tg.User); ok && usr.ID == p.UserID {
					nextOffsetPeer = usr.AsInputPeer()
					break
				}
			}
		case *tg.PeerChat:
			nextOffsetPeer = &tg.InputPeerChat{ChatID: p.ChatID}
		case *tg.PeerChannel:
			for _, c := range chats {
				if ch, ok := c.(*tg.Channel); ok && ch.ID == p.ChannelID {
					nextOffsetPeer = ch.AsInputPeer()
					break
				}
			}
		}
		if nextOffsetPeer == nil {
			break
		}
		offsetPeer = nextOffsetPeer

		for _, m := range messages {
			if msg, ok := m.(*tg.Message); ok && msg.ID == offsetID {
				offsetDate = msg.Date
				break
			}
		}
	}

	return nil, fmt.Errorf("channel %d not found in dialogs", chID)
}

func resolveChannel(ctx context.Context, client *gotgproto.Client, chID int64) (*tg.InputChannel, error) {
	peer := client.PeerStorage.GetInputPeerById(chID)
	if p, ok := peer.(*tg.InputPeerChannel); ok && p.AccessHash != 0 {
		return &tg.InputChannel{
			ChannelID:  p.ChannelID,
			AccessHash: p.AccessHash,
		}, nil
	}
	channels, err := client.API().ChannelsGetChannels(ctx, []tg.InputChannelClass{
		&tg.InputChannel{ChannelID: chID},
	})
	if err == nil {
		chats := channels.GetChats()
		if len(chats) > 0 {
			if ch, ok := chats[0].(*tg.Channel); ok && ch.AccessHash != 0 {
				return ch.AsInput(), nil
			}
		}
	}
	return resolveChannelFromDialogs(ctx, client, chID)
}

func connectWithTimeout(apiID int, apiHash, botToken, userSession string, timeout time.Duration) (*gotgproto.Client, error) {
	type res struct {
		client *gotgproto.Client
		err    error
	}
	ch := make(chan res, 1)
	go func() {
		var c *gotgproto.Client
		var err error
		if userSession != "" {
			c, err = gotgproto.NewClient(
				apiID,
				apiHash,
				gotgproto.ClientTypePhone(""),
				&gotgproto.ClientOpts{
					Session:          sessionMaker.PyrogramSession(userSession),
					DisableCopyright: true,
				},
			)
		} else {
			c, err = gotgproto.NewClient(
				apiID,
				apiHash,
				gotgproto.ClientTypeBot(botToken),
				&gotgproto.ClientOpts{
					Session:          sessionMaker.SimpleSession(),
					DisableCopyright: true,
				},
			)
		}
		ch <- res{c, err}
	}()
	select {
	case r := <-ch:
		return r.client, r.err
	case <-time.After(timeout):
		return nil, fmt.Errorf("NewClient timed out after %s", timeout)
	}
}

func floodWaitSeconds(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	m := floodWaitRe.FindStringSubmatch(err.Error())
	if len(m) != 2 {
		return 0, false
	}
	sec, convErr := strconv.Atoi(m[1])
	if convErr != nil {
		return 0, false
	}
	return sec, true
}

func isFatalError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, code := range fatalErrors {
		if strings.Contains(msg, code) {
			return true
		}
	}
	return false
}

func hasAnySuffix(key string, suffixes []string) bool {
	lower := strings.ToLower(key)
	for _, suf := range suffixes {
		if strings.HasSuffix(lower, suf) {
			return true
		}
	}
	return false
}

func saveIndexAtomic(path string, idxData map[string]map[string]int) error {
	out, err := json.MarshalIndent(idxData, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func deleteBatchWithRetry(client *gotgproto.Client, inputChannel *tg.InputChannel, ids []int, chatID string, batchIdx, totalBatches int) (int, error) {
	floodRetries := 0
	transientRetries := 0
	const maxFloodRetries = 10
	const maxTransientRetries = 5
	backoffs := []time.Duration{3 * time.Second, 6 * time.Second, 10 * time.Second, 10 * time.Second, 10 * time.Second}

	for {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		res, err := client.API().ChannelsDeleteMessages(ctx, &tg.ChannelsDeleteMessagesRequest{
			Channel: inputChannel,
			ID:      ids,
		})
		cancel()
		if err == nil {
			return res.PtsCount, nil
		}

		if fwSec, ok := floodWaitSeconds(err); ok {
			floodRetries++
			if floodRetries > maxFloodRetries {
				return 0, fmt.Errorf("exceeded max FLOOD_WAIT retries (%d) on batch %d/%d: %w", maxFloodRetries, batchIdx, totalBatches, err)
			}
			wait := time.Duration(fwSec+1) * time.Second
			fmt.Printf("[%s] batch %d/%d FLOOD_WAIT %ds, sleeping %s (retry %d/%d)\n",
				chatID, batchIdx, totalBatches, fwSec, wait, floodRetries, maxFloodRetries)
			time.Sleep(wait)
			continue
		}

		if isFatalError(err) {
			return 0, fmt.Errorf("fatal error deleting batch %d/%d in %s: %w", batchIdx, totalBatches, chatID, err)
		}

		transientRetries++
		if transientRetries > maxTransientRetries {
			return 0, fmt.Errorf("exceeded max transient retries (%d) on batch %d/%d in %s: %w", maxTransientRetries, batchIdx, totalBatches, chatID, err)
		}
		wait := backoffs[transientRetries-1]
		fmt.Printf("[%s] batch %d/%d transient error: %v; retrying in %s (%d/%d)\n",
			chatID, batchIdx, totalBatches, err, wait, transientRetries, maxTransientRetries)
		time.Sleep(wait)
	}
}

func main() {
	envFile := flag.String("env", "fsb.env", "Path to .env file with API_ID, API_HASH, BOT_TOKEN")
	indexFile := flag.String("index", "video-index.json", "Path to video-index.json")
	suffixesStr := flag.String("suffixes", "-ld,-aac,-opus", "Comma-separated case-insensitive suffixes to remove")
	batchSize := flag.Int("batch-size", 100, "Messages per delete batch (1..100)")
	intervalMs := flag.Int("interval-ms", 500, "Delay in ms between delete batches")
	connectTimeout := flag.Duration("connect-timeout", 30*time.Second, "Timeout for MTProto bot connection")
	dryRun := flag.Bool("dry-run", false, "Print deletion summary without connecting or modifying files")
	flag.Parse()

	if *batchSize < 1 || *batchSize > 100 {
		fmt.Fprintf(os.Stderr, "--batch-size must be between 1 and 100, got %d\n", *batchSize)
		os.Exit(1)
	}

	var suffixes []string
	for _, s := range strings.Split(*suffixesStr, ",") {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" {
			suffixes = append(suffixes, s)
		}
	}
	if len(suffixes) == 0 {
		fmt.Fprintln(os.Stderr, "--suffixes must not be empty")
		os.Exit(1)
	}

	if err := godotenv.Load(*envFile); err != nil {
		fmt.Fprintf(os.Stderr, "load env %s failed: %v\n", *envFile, err)
		os.Exit(1)
	}
	apiID, err := strconv.Atoi(os.Getenv("API_ID"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid API_ID: %v\n", err)
		os.Exit(1)
	}
	apiHash := os.Getenv("API_HASH")
	botToken := os.Getenv("BOT_TOKEN")
	userSession := strings.TrimSpace(os.Getenv("USER_SESSION"))
	if apiHash == "" || (userSession == "" && botToken == "") {
		fmt.Fprintln(os.Stderr, "missing API_HASH or USER_SESSION/BOT_TOKEN")
		os.Exit(1)
	}

	rawIdx, err := os.ReadFile(*indexFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read index %s failed: %v\n", *indexFile, err)
		os.Exit(1)
	}
	rawIdx = bytes.TrimPrefix(rawIdx, []byte{0xef, 0xbb, 0xbf})
	var idxData map[string]map[string]int
	if err := json.Unmarshal(rawIdx, &idxData); err != nil {
		fmt.Fprintf(os.Stderr, "parse index failed: %v\n", err)
		os.Exit(1)
	}

	chatIDs := make([]string, 0, len(idxData))
	for chatID := range idxData {
		chatIDs = append(chatIDs, chatID)
	}
	sort.Strings(chatIDs)

	targetsByChat := make(map[string][]targetEntry, len(chatIDs))
	totalDelete := 0
	totalKeep := 0

	fmt.Printf("Suffixes to remove: %v\n", suffixes)
	for _, chatID := range chatIDs {
		entries := idxData[chatID]
		keepIDs := make(map[int]string)
		var targets []targetEntry

		for k, mid := range entries {
			if hasAnySuffix(k, suffixes) {
				targets = append(targets, targetEntry{Key: k, MsgID: mid})
			} else {
				keepIDs[mid] = k
			}
		}

		for _, t := range targets {
			if keepKey, exists := keepIDs[t.MsgID]; exists {
				fmt.Fprintf(os.Stderr, "SAFETY ABORT: chat=%s msg_id=%d overlaps between delete key %q and keep key %q\n",
					chatID, t.MsgID, t.Key, keepKey)
				os.Exit(1)
			}
		}

		sort.Slice(targets, func(i, j int) bool {
			if targets[i].MsgID != targets[j].MsgID {
				return targets[i].MsgID < targets[j].MsgID
			}
			return targets[i].Key < targets[j].Key
		})

		keepCount := len(entries) - len(targets)
		targetsByChat[chatID] = targets
		totalDelete += len(targets)
		totalKeep += keepCount
		fmt.Printf("Chat %s: delete=%d, keep=%d, total=%d\n", chatID, len(targets), keepCount, len(entries))
	}
	fmt.Printf("Total: delete=%d, keep=%d\n", totalDelete, totalKeep)

	if *dryRun || totalDelete == 0 {
		if *dryRun {
			fmt.Println("Dry run complete. No Telegram messages deleted and no files modified.")
		} else {
			fmt.Println("Nothing to delete.")
		}
		return
	}

	if userSession != "" {
		fmt.Println("Connecting to Telegram using USER_SESSION...")
	} else {
		fmt.Println("Connecting to Telegram using BOT_TOKEN...")
	}
	client, err := connectWithTimeout(apiID, apiHash, botToken, userSession, *connectTimeout)
	if err != nil {
		fmt.Fprintf(os.Stderr, "connect failed: %v\n", err)
		os.Exit(1)
	}
	defer client.Stop()
	if client.Self.Username != "" {
		fmt.Printf("Connected as @%s (id=%d)\n", client.Self.Username, client.Self.ID)
	} else {
		fmt.Printf("Connected as %s (id=%d)\n", strings.TrimSpace(client.Self.FirstName+" "+client.Self.LastName), client.Self.ID)
	}

	interval := time.Duration(*intervalMs) * time.Millisecond
	grandDeleted := 0

	for _, chatID := range chatIDs {
		targets := targetsByChat[chatID]
		if len(targets) == 0 {
			continue
		}

		channelID, err := parseChannelID(chatID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "parseChannelID %s failed: %v\n", chatID, err)
			os.Exit(1)
		}

		resolveCtx, resolveCancel := context.WithTimeout(context.Background(), 30*time.Second)
		inputChannel, err := resolveChannel(resolveCtx, client, channelID)
		resolveCancel()
		if err != nil {
			fmt.Fprintf(os.Stderr, "resolveChannel %s failed: %v\n", chatID, err)
			os.Exit(1)
		}
		fmt.Printf("Resolved channel %s (channel_id=%d)\n", chatID, inputChannel.ChannelID)

		totalBatches := (len(targets) + *batchSize - 1) / *batchSize
		chatDeleted := 0
		zeroPtsBatches := 0

		for b := 0; b < totalBatches; b++ {
			start := b * *batchSize
			end := start + *batchSize
			if end > len(targets) {
				end = len(targets)
			}
			batch := targets[start:end]

			seen := make(map[int]struct{}, len(batch))
			ids := make([]int, 0, len(batch))
			for _, t := range batch {
				if _, ok := seen[t.MsgID]; !ok {
					seen[t.MsgID] = struct{}{}
					ids = append(ids, t.MsgID)
				}
			}

			ptsCount, err := deleteBatchWithRetry(client, inputChannel, ids, chatID, b+1, totalBatches)
			if err != nil {
				fmt.Fprintf(os.Stderr, "ABORT: %v\n", err)
				os.Exit(1)
			}

			if ptsCount == 0 {
				zeroPtsBatches++
			} else {
				zeroPtsBatches = 0
			}

			for _, t := range batch {
				delete(idxData[chatID], t.Key)
			}
			if err := saveIndexAtomic(*indexFile, idxData); err != nil {
				fmt.Fprintf(os.Stderr, "ABORT: save index failed after deleting batch %d/%d in %s: %v\n", b+1, totalBatches, chatID, err)
				os.Exit(1)
			}

			chatDeleted += len(batch)
			grandDeleted += len(batch)
			remaining := len(targets) - chatDeleted

			if b == 0 || b == totalBatches-1 || (b+1)%10 == 0 || ptsCount == 0 {
				fmt.Printf("[%s] batch %d/%d: deleted %d keys (msg_ids=%d, pts_count=%d), chat_done=%d/%d, remaining=%d\n",
					chatID, b+1, totalBatches, len(batch), len(ids), ptsCount, chatDeleted, len(targets), remaining)
			}

			if zeroPtsBatches >= 3 {
				fmt.Fprintf(os.Stderr, "ABORT: %d consecutive batches returned pts_count=0 in %s; stopping to inspect\n", zeroPtsBatches, chatID)
				os.Exit(1)
			}

			if b < totalBatches-1 && interval > 0 {
				time.Sleep(interval)
			}
		}

		fmt.Printf("[%s] DONE: deleted %d keys, remaining_in_index=%d\n", chatID, chatDeleted, len(idxData[chatID]))
	}

	fmt.Printf("ALL DONE: total deleted=%d keys\n", grandDeleted)
}
