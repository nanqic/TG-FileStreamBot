package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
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

var floodWaitRe = regexp.MustCompile(`FLOOD_WAIT(?:_|\s*\()(\d+)`)

type remoteMsg struct {
	ID       int
	Date     time.Time
	Kind     string
	FileName string
	Size     int64
	Caption  string
}

type mismatchItem struct {
	Key      string
	MsgID    int
	FileName string
	Stem     string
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

func connectWithTimeout(apiID int, apiHash, userSession string, timeout time.Duration) (*gotgproto.Client, error) {
	type res struct {
		client *gotgproto.Client
		err    error
	}
	ch := make(chan res, 1)
	go func() {
		c, err := gotgproto.NewClient(
			apiID,
			apiHash,
			gotgproto.ClientTypePhone(""),
			&gotgproto.ClientOpts{
				Session:          sessionMaker.PyrogramSession(userSession),
				DisableCopyright: true,
			},
		)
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

func parseMsgClass(m tg.MessageClass) (remoteMsg, bool) {
	cst := time.FixedZone("CST", 8*3600)
	switch msg := m.(type) {
	case *tg.MessageService:
		return remoteMsg{
			ID:   msg.ID,
			Date: time.Unix(int64(msg.Date), 0).In(cst),
			Kind: "service",
		}, true
	case *tg.Message:
		rm := remoteMsg{
			ID:      msg.ID,
			Date:    time.Unix(int64(msg.Date), 0).In(cst),
			Kind:    "text/other",
			Caption: msg.Message,
		}
		if msg.Media != nil {
			switch media := msg.Media.(type) {
			case *tg.MessageMediaDocument:
				rm.Kind = "document"
				if doc, ok := media.Document.AsNotEmpty(); ok {
					rm.Size = doc.Size
					for _, attr := range doc.Attributes {
						if fn, ok := attr.(*tg.DocumentAttributeFilename); ok {
							rm.FileName = fn.FileName
							break
						}
					}
				}
			case *tg.MessageMediaPhoto:
				rm.Kind = "photo"
			default:
				rm.Kind = fmt.Sprintf("%T", msg.Media)
			}
		}
		return rm, true
	default:
		return remoteMsg{}, false
	}
}

func fetchHistoryPage(client *gotgproto.Client, peer *tg.InputPeerChannel, offsetID int, chatID string) ([]tg.MessageClass, error) {
	floodRetries := 0
	transientRetries := 0
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		res, err := client.API().MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
			Peer:     peer,
			OffsetID: offsetID,
			Limit:    100,
		})
		cancel()
		if err == nil {
			switch h := res.(type) {
			case *tg.MessagesChannelMessages:
				return h.Messages, nil
			case *tg.MessagesMessages:
				return h.Messages, nil
			case *tg.MessagesMessagesSlice:
				return h.Messages, nil
			default:
				return nil, fmt.Errorf("unexpected history response type %T", res)
			}
		}

		if fwSec, ok := floodWaitSeconds(err); ok {
			floodRetries++
			if floodRetries > 10 {
				return nil, fmt.Errorf("exceeded max FLOOD_WAIT retries in %s: %w", chatID, err)
			}
			wait := time.Duration(fwSec+1) * time.Second
			fmt.Printf("[%s] offset=%d FLOOD_WAIT %ds, sleeping %s\n", chatID, offsetID, fwSec, wait)
			time.Sleep(wait)
			continue
		}

		transientRetries++
		if transientRetries > 5 {
			return nil, fmt.Errorf("exceeded max transient retries in %s offset=%d: %w", chatID, offsetID, err)
		}
		time.Sleep(3 * time.Second)
	}
}

func isFatalDeleteError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, code := range []string{"MESSAGE_DELETE_FORBIDDEN", "CHAT_ADMIN_REQUIRED", "CHANNEL_PRIVATE", "AUTH_KEY_UNREGISTERED"} {
		if strings.Contains(msg, code) {
			return true
		}
	}
	return false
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
				return 0, fmt.Errorf("exceeded max FLOOD_WAIT retries (%d) on batch %d/%d in %s: %w", maxFloodRetries, batchIdx, totalBatches, chatID, err)
			}
			wait := time.Duration(fwSec+1) * time.Second
			fmt.Printf("[%s] purge extra batch %d/%d FLOOD_WAIT %ds, sleeping %s (retry %d/%d)\n",
				chatID, batchIdx, totalBatches, fwSec, wait, floodRetries, maxFloodRetries)
			time.Sleep(wait)
			continue
		}

		if isFatalDeleteError(err) {
			return 0, fmt.Errorf("fatal error deleting batch %d/%d in %s: %w", batchIdx, totalBatches, chatID, err)
		}

		transientRetries++
		if transientRetries > maxTransientRetries {
			return 0, fmt.Errorf("exceeded max transient retries (%d) on batch %d/%d in %s: %w", maxTransientRetries, batchIdx, totalBatches, chatID, err)
		}
		wait := backoffs[transientRetries-1]
		fmt.Printf("[%s] purge extra batch %d/%d transient error: %v; retrying in %s (%d/%d)\n",
			chatID, batchIdx, totalBatches, err, wait, transientRetries, maxTransientRetries)
		time.Sleep(wait)
	}
}

func printLimit(n, max int) int {
	if n > max {
		return max
	}
	return n
}

func main() {
	envFile := flag.String("env", "fsb.env", "Path to .env file")
	indexFile := flag.String("index", "video-index.json", "Path to video-index.json")
	intervalMs := flag.Int("interval-ms", 500, "Delay between history pages in ms")
	deleteIntervalMs := flag.Int("delete-interval-ms", 500, "Delay in ms between delete batches")
	purgeExtra := flag.Bool("purge-extra", false, "Delete all unindexed media messages (extraDocs) from Telegram")
	connectTimeout := flag.Duration("connect-timeout", 30*time.Second, "Timeout for MTProto connection")
	maxShow := flag.Int("max-show", 50, "Max anomaly items to print per category")
	flag.Parse()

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
	userSession := strings.TrimSpace(os.Getenv("USER_SESSION"))
	if apiHash == "" || userSession == "" {
		fmt.Fprintln(os.Stderr, "missing API_HASH or USER_SESSION (USER_SESSION is required for MessagesGetHistory)")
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
	for cid := range idxData {
		chatIDs = append(chatIDs, cid)
	}
	sort.Strings(chatIDs)

	fmt.Println("Connecting to Telegram using USER_SESSION...")
	client, err := connectWithTimeout(apiID, apiHash, userSession, *connectTimeout)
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

	for _, chatID := range chatIDs {
		entries := idxData[chatID]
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
		peer := &tg.InputPeerChannel{
			ChannelID:  inputChannel.ChannelID,
			AccessHash: inputChannel.AccessHash,
		}

		fmt.Printf("\n=== AUDITING %s (index=%d) ===\n", chatID, len(entries))
		remoteMsgs := make(map[int]remoteMsg)
		offsetID := 0
		pages := 0
		for {
			msgs, err := fetchHistoryPage(client, peer, offsetID, chatID)
			if err != nil {
				fmt.Fprintf(os.Stderr, "fetchHistory failed for %s: %v\n", chatID, err)
				os.Exit(1)
			}
			if len(msgs) == 0 {
				break
			}
			pages++
			minID := 0
			for _, m := range msgs {
				rm, ok := parseMsgClass(m)
				if !ok {
					continue
				}
				remoteMsgs[rm.ID] = rm
				if minID == 0 || rm.ID < minID {
					minID = rm.ID
				}
			}
			if minID == 0 || (offsetID != 0 && minID >= offsetID) {
				break
			}
			offsetID = minID
			if pages%25 == 0 {
				fmt.Printf("  scanned %d pages, collected %d messages (last offsetID=%d)\n", pages, len(remoteMsgs), offsetID)
			}
			if interval > 0 {
				time.Sleep(interval)
			}
		}

		docCount := 0
		serviceCount := 0
		textCount := 0
		photoCount := 0
		otherCount := 0
		for _, rm := range remoteMsgs {
			switch rm.Kind {
			case "document":
				docCount++
			case "service":
				serviceCount++
			case "text/other":
				textCount++
			case "photo":
				photoCount++
			default:
				otherCount++
			}
		}

		// Build idToKeys
		idToKeys := make(map[int][]string, len(entries))
		for k, mid := range entries {
			idToKeys[mid] = append(idToKeys[mid], k)
		}

		var dupIDs []int
		for mid, ks := range idToKeys {
			if len(ks) > 1 {
				dupIDs = append(dupIDs, mid)
			}
		}
		sort.Ints(dupIDs)

		type keyID struct {
			Key   string
			MsgID int
		}
		var missingInTG []keyID
		var nonDocIndexed []struct {
			Key   string
			MsgID int
			Kind  string
		}
		var exactMismatches []mismatchItem
		var caseOnlyMismatches []mismatchItem

		keys := make([]string, 0, len(entries))
		for k := range entries {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		for _, k := range keys {
			mid := entries[k]
			rm, ok := remoteMsgs[mid]
			if !ok {
				missingInTG = append(missingInTG, keyID{Key: k, MsgID: mid})
				continue
			}
			if rm.Kind != "document" {
				nonDocIndexed = append(nonDocIndexed, struct {
					Key   string
					MsgID int
					Kind  string
				}{Key: k, MsgID: mid, Kind: rm.Kind})
				continue
			}
			stem := strings.TrimSuffix(rm.FileName, filepath.Ext(rm.FileName))
			if stem != k {
				if strings.EqualFold(stem, k) {
					caseOnlyMismatches = append(caseOnlyMismatches, mismatchItem{
						Key: k, MsgID: mid, FileName: rm.FileName, Stem: stem,
					})
				} else {
					exactMismatches = append(exactMismatches, mismatchItem{
						Key: k, MsgID: mid, FileName: rm.FileName, Stem: stem,
					})
				}
			}
		}

		var extraDocs []remoteMsg
		var extraText []remoteMsg
		for mid, rm := range remoteMsgs {
			if _, indexed := idToKeys[mid]; indexed {
				continue
			}
			switch rm.Kind {
			case "service":
				continue
			case "text/other":
				extraText = append(extraText, rm)
			default:
				extraDocs = append(extraDocs, rm)
			}
		}
		sort.Slice(extraDocs, func(i, j int) bool { return extraDocs[i].ID < extraDocs[j].ID })
		sort.Slice(extraText, func(i, j int) bool { return extraText[i].ID < extraText[j].ID })

		fmt.Printf("Summary %s (pages=%d):\n", chatID, pages)
		fmt.Printf("  index_entries=%d | tg_total=%d (document=%d, photo=%d, text=%d, service=%d, other=%d)\n",
			len(entries), len(remoteMsgs), docCount, photoCount, textCount, serviceCount, otherCount)
		fmt.Printf("  duplicate_msg_ids_in_index=%d\n", len(dupIDs))
		fmt.Printf("  missing_in_tg=%d\n", len(missingInTG))
		fmt.Printf("  non_document_indexed=%d\n", len(nonDocIndexed))
		fmt.Printf("  extra_media_in_tg=%d\n", len(extraDocs))
		fmt.Printf("  extra_text_in_tg=%d\n", len(extraText))
		fmt.Printf("  filename_mismatch=%d (case_only=%d)\n", len(exactMismatches), len(caseOnlyMismatches))

		if len(dupIDs) > 0 {
			fmt.Println("  [DUP IDs]:")
			for _, mid := range dupIDs[:printLimit(len(dupIDs), *maxShow)] {
				fmt.Printf("    msg_id=%d -> %v\n", mid, idToKeys[mid])
			}
		}
		if len(missingInTG) > 0 {
			fmt.Println("  [MISSING IN TG]:")
			for _, it := range missingInTG[:printLimit(len(missingInTG), *maxShow)] {
				fmt.Printf("    key=%s msg_id=%d\n", it.Key, it.MsgID)
			}
		}
		if len(nonDocIndexed) > 0 {
			fmt.Println("  [NON-DOCUMENT INDEXED]:")
			for _, it := range nonDocIndexed[:printLimit(len(nonDocIndexed), *maxShow)] {
				fmt.Printf("    key=%s msg_id=%d kind=%s\n", it.Key, it.MsgID, it.Kind)
			}
		}
		if len(extraDocs) > 0 {
			fmt.Println("  [EXTRA MEDIA IN TG]:")
			for _, rm := range extraDocs[:printLimit(len(extraDocs), *maxShow)] {
				fmt.Printf("    msg_id=%d | kind=%s | name=%q | size=%d | date=%s | caption=%q\n",
					rm.ID, rm.Kind, rm.FileName, rm.Size, rm.Date.Format("2006-01-02 15:04:05"), rm.Caption)
			}
		}
		if len(extraText) > 0 {
			fmt.Println("  [EXTRA TEXT IN TG]:")
			for _, rm := range extraText[:printLimit(len(extraText), *maxShow)] {
				fmt.Printf("    msg_id=%d | date=%s | text=%q\n",
					rm.ID, rm.Date.Format("2006-01-02 15:04:05"), rm.Caption)
			}
		}
		if len(exactMismatches) > 0 {
			fmt.Println("  [FILENAME MISMATCH]:")
			for _, it := range exactMismatches[:printLimit(len(exactMismatches), *maxShow)] {
				fmt.Printf("    key=%s | msg_id=%d | tg_name=%q | stem=%q\n", it.Key, it.MsgID, it.FileName, it.Stem)
			}
		}
		if len(caseOnlyMismatches) > 0 {
			fmt.Println("  [CASE-ONLY MISMATCH]:")
			for _, it := range caseOnlyMismatches[:printLimit(len(caseOnlyMismatches), *maxShow)] {
				fmt.Printf("    key=%s | msg_id=%d | tg_name=%q | stem=%q\n", it.Key, it.MsgID, it.FileName, it.Stem)
			}
		}

		if *purgeExtra && len(extraDocs) > 0 {
			if len(missingInTG) > 0 {
				fmt.Fprintf(os.Stderr, "SAFETY ABORT: chat=%s has missing_in_tg=%d; refusing to purge extra media\n", chatID, len(missingInTG))
				os.Exit(1)
			}
			for _, rm := range extraDocs {
				if _, indexed := idToKeys[rm.ID]; indexed {
					fmt.Fprintf(os.Stderr, "SAFETY ABORT: chat=%s msg_id=%d is indexed but appeared in extraDocs\n", chatID, rm.ID)
					os.Exit(1)
				}
				if rm.Kind == "service" {
					fmt.Fprintf(os.Stderr, "SAFETY ABORT: chat=%s msg_id=%d is a service message\n", chatID, rm.ID)
					os.Exit(1)
				}
			}

			delInterval := time.Duration(*deleteIntervalMs) * time.Millisecond
			const batchSize = 100
			totalBatches := (len(extraDocs) + batchSize - 1) / batchSize
			done := 0
			totalPts := 0

			for b := 0; b < totalBatches; b++ {
				start := b * batchSize
				end := start + batchSize
				if end > len(extraDocs) {
					end = len(extraDocs)
				}
				ids := make([]int, 0, end-start)
				for _, rm := range extraDocs[start:end] {
					ids = append(ids, rm.ID)
				}

				ptsCount, err := deleteBatchWithRetry(client, inputChannel, ids, chatID, b+1, totalBatches)
				if err != nil {
					fmt.Fprintf(os.Stderr, "ABORT: %v\n", err)
					os.Exit(1)
				}
				done += len(ids)
				totalPts += ptsCount
				fmt.Printf("[%s] purge extra batch %d/%d: deleted %d msgs (pts_count=%d), done=%d/%d\n",
					chatID, b+1, totalBatches, len(ids), ptsCount, done, len(extraDocs))

				if b < totalBatches-1 && delInterval > 0 {
					time.Sleep(delInterval)
				}
			}
			fmt.Printf("[%s] PURGE EXTRA DONE: requested=%d, pts_deleted=%d\n", chatID, len(extraDocs), totalPts)
		}
	}
}
