package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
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

type FoundMsg struct {
	ID       int
	Date     time.Time
	Kind     string
	FileName string
	Size     int64
	MimeType string
	Caption  string
	Source   string
}

func parseChannelID(chatIDStr string) (int64, error) {
	chatID, err := strconv.ParseInt(strings.TrimSpace(chatIDStr), 10, 64)
	if err != nil || chatID >= -channelIDOffset {
		return 0, fmt.Errorf("expected Bot API supergroup/channel chat_id (-100...), got %q", chatIDStr)
	}
	return -chatID - channelIDOffset, nil
}

func resolveChannel(ctx context.Context, client *gotgproto.Client, chID int64) (*tg.InputChannel, error) {
	peer := client.PeerStorage.GetInputPeerById(chID)
	if p, ok := peer.(*tg.InputPeerChannel); ok {
		return &tg.InputChannel{
			ChannelID:  p.ChannelID,
			AccessHash: p.AccessHash,
		}, nil
	}
	channels, err := client.API().ChannelsGetChannels(ctx, []tg.InputChannelClass{
		&tg.InputChannel{ChannelID: chID},
	})
	if err != nil {
		return nil, err
	}
	chats := channels.GetChats()
	if len(chats) == 0 {
		return nil, errors.New("no channels found")
	}
	ch, ok := chats[0].(*tg.Channel)
	if !ok {
		return nil, fmt.Errorf("unexpected chat type %T", chats[0])
	}
	return ch.AsInput(), nil
}

func parseMsg(m tg.MessageClass, source string) (*FoundMsg, bool) {
	msg, ok := m.(*tg.Message)
	if !ok {
		return nil, false
	}
	fm := &FoundMsg{
		ID:      msg.ID,
		Date:    time.Unix(int64(msg.Date), 0).In(time.FixedZone("CST", 8*3600)),
		Kind:    "text/other",
		Caption: msg.Message,
		Source:  source,
	}
	if msg.Media != nil {
		switch media := msg.Media.(type) {
		case *tg.MessageMediaDocument:
			fm.Kind = "document"
			if doc, ok := media.Document.AsNotEmpty(); ok {
				fm.Size = doc.Size
				fm.MimeType = doc.MimeType
				for _, attr := range doc.Attributes {
					if fn, ok := attr.(*tg.DocumentAttributeFilename); ok {
						fm.FileName = fn.FileName
						break
					}
				}
			}
		case *tg.MessageMediaPhoto:
			fm.Kind = "photo"
		default:
			fm.Kind = fmt.Sprintf("%T", msg.Media)
		}
	}
	return fm, true
}

func fetchBatch(ctx context.Context, client *gotgproto.Client, ch *tg.InputChannel, ids []int, source string) ([]*FoundMsg, error) {
	reqIDs := make([]tg.InputMessageClass, 0, len(ids))
	for _, id := range ids {
		reqIDs = append(reqIDs, &tg.InputMessageID{ID: id})
	}
	res, err := client.API().ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
		Channel: ch,
		ID:      reqIDs,
	})
	if err != nil {
		return nil, err
	}
	msgs, ok := res.(*tg.MessagesChannelMessages)
	if !ok {
		return nil, fmt.Errorf("unexpected response type %T", res)
	}
	var out []*FoundMsg
	for _, m := range msgs.Messages {
		if fm, ok := parseMsg(m, source); ok {
			out = append(out, fm)
		}
	}
	return out, nil
}

func connectWithTimeout(apiID int, apiHash, botToken string, timeout time.Duration) (*gotgproto.Client, error) {
	type res struct {
		client *gotgproto.Client
		err    error
	}
	ch := make(chan res, 1)
	go func() {
		c, err := gotgproto.NewClient(
			apiID,
			apiHash,
			gotgproto.ClientTypeBot(botToken),
			&gotgproto.ClientOpts{
				Session:          sessionMaker.SimpleSession(),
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

func main() {
	envFile := flag.String("env", "fsb.env", "Path to .env file with API_ID, API_HASH, BOT_TOKEN")
	indexFile := flag.String("index", "video-index.json", "Path to video-index.json")
	chatIDStr := flag.String("chat-id", "", "Target supergroup/channel chat_id (e.g. -1003976780065)")
	localDir := flag.String("dir", "", "Optional local directory to reconcile filenames and sizes against")
	gapStart := flag.Int("gap-start", 0, "Start message ID for unindexed gap scan (0 = max(1, maxID-1000))")
	connectTimeout := flag.Duration("connect-timeout", 30*time.Second, "Timeout for MTProto bot connection")
	flag.Parse()

	if strings.TrimSpace(*chatIDStr) == "" {
		fmt.Fprintln(os.Stderr, "--chat-id is required (e.g. -1003976780065)")
		os.Exit(1)
	}
	channelID, err := parseChannelID(*chatIDStr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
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
	if apiHash == "" || botToken == "" {
		fmt.Fprintln(os.Stderr, "missing API_HASH or BOT_TOKEN")
		os.Exit(1)
	}

	localFiles := make(map[string]int64)
	var localNames []string
	if *localDir != "" {
		entries, err := os.ReadDir(*localDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "read dir %s failed: %v\n", *localDir, err)
			os.Exit(1)
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			info, err := e.Info()
			if err != nil {
				fmt.Fprintf(os.Stderr, "stat %s failed: %v\n", e.Name(), err)
				os.Exit(1)
			}
			localFiles[e.Name()] = info.Size()
			localNames = append(localNames, e.Name())
		}
		sort.Strings(localNames)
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
	groupMap := idxData[*chatIDStr]
	indexedIDs := make(map[int]string, len(groupMap))
	maxID := 0
	for k, mid := range groupMap {
		indexedIDs[mid] = k
		if mid > maxID {
			maxID = mid
		}
	}

	effectiveGapStart := *gapStart
	if effectiveGapStart <= 0 {
		effectiveGapStart = maxID - 1000
		if effectiveGapStart < 1 {
			effectiveGapStart = 1
		}
	}
	var gapIDs []int
	for id := effectiveGapStart; id <= maxID; id++ {
		if _, ok := indexedIDs[id]; !ok {
			gapIDs = append(gapIDs, id)
		}
	}
	fmt.Printf("Index stats for %s: count=%d, maxID=%d, gaps(%d..%d)=%d\n",
		*chatIDStr, len(groupMap), maxID, effectiveGapStart, maxID, len(gapIDs))

	fmt.Println("Connecting...")
	client, err := connectWithTimeout(apiID, apiHash, botToken, *connectTimeout)
	if err != nil {
		fmt.Fprintf(os.Stderr, "connect failed: %v\n", err)
		os.Exit(1)
	}
	defer client.Stop()
	fmt.Printf("Connected as @%s\n", client.Self.Username)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	inputChannel, err := resolveChannel(ctx, client, channelID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "resolveChannel failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Resolved channel %d (access_hash ok)\n", inputChannel.ChannelID)

	var tailMsgs []*FoundMsg
	for start := maxID + 1; ; start += 100 {
		batch := make([]int, 0, 100)
		for i := 0; i < 100; i++ {
			batch = append(batch, start+i)
		}
		found, err := fetchBatch(ctx, client, inputChannel, batch, "tail")
		if err != nil {
			fmt.Fprintf(os.Stderr, "tail fetchBatch(%d..%d) failed: %v\n", start, start+99, err)
			os.Exit(1)
		}
		if len(found) == 0 {
			fmt.Printf("Tail scan stopped at empty batch %d..%d\n", start, start+99)
			break
		}
		tailMsgs = append(tailMsgs, found...)
		time.Sleep(250 * time.Millisecond)
	}

	var gapMsgs []*FoundMsg
	for i := 0; i < len(gapIDs); i += 100 {
		end := i + 100
		if end > len(gapIDs) {
			end = len(gapIDs)
		}
		batch := gapIDs[i:end]
		found, err := fetchBatch(ctx, client, inputChannel, batch, "gap")
		if err != nil {
			fmt.Fprintf(os.Stderr, "gap fetchBatch(%d..%d) failed: %v\n", batch[0], batch[len(batch)-1], err)
			os.Exit(1)
		}
		gapMsgs = append(gapMsgs, found...)
		time.Sleep(250 * time.Millisecond)
	}

	if *localDir != "" {
		allFound := append([]*FoundMsg{}, tailMsgs...)
		allFound = append(allFound, gapMsgs...)
		sort.Slice(allFound, func(i, j int) bool { return allFound[i].ID < allFound[j].ID })

		byName := make(map[string][]*FoundMsg)
		for _, fm := range allFound {
			if fm.Kind == "document" && fm.FileName != "" {
				if _, isTarget := localFiles[fm.FileName]; isTarget {
					byName[fm.FileName] = append(byName[fm.FileName], fm)
				}
			}
		}

		fmt.Printf("\n=== TARGET FILES RECONCILIATION (%s) ===\n", *localDir)
		for _, name := range localNames {
			localSize := localFiles[name]
			matches := byName[name]
			fmt.Printf("FILE: %s | local_size=%d (%.2f MiB) | matches=%d\n",
				name, localSize, float64(localSize)/(1024*1024), len(matches))
			for _, m := range matches {
				fmt.Printf("  -> msg_id=%d | remote_size=%d | size_match=%v | date=%s | source=%s | mime=%s\n",
					m.ID, m.Size, m.Size == localSize, m.Date.Format("2006-01-02 15:04:05"), m.Source, m.MimeType)
			}
		}
	}

	fmt.Printf("\n=== ALL FOUND MESSAGES IN GAPS (%d..%d): total=%d ===\n", effectiveGapStart, maxID, len(gapMsgs))
	sort.Slice(gapMsgs, func(i, j int) bool { return gapMsgs[i].ID < gapMsgs[j].ID })
	for _, m := range gapMsgs {
		fmt.Printf("msg_id=%d | date=%s | kind=%s | name=%q | size=%d | caption=%q\n",
			m.ID, m.Date.Format("2006-01-02 15:04:05"), m.Kind, m.FileName, m.Size, m.Caption)
	}

	fmt.Printf("\n=== ALL TAIL MESSAGES (msg_id > %d): total=%d ===\n", maxID, len(tailMsgs))
	sort.Slice(tailMsgs, func(i, j int) bool { return tailMsgs[i].ID < tailMsgs[j].ID })
	for _, m := range tailMsgs {
		fmt.Printf("msg_id=%d | date=%s | kind=%s | name=%q | size=%d | caption=%q\n",
			m.ID, m.Date.Format("2006-01-02 15:04:05"), m.Kind, m.FileName, m.Size, m.Caption)
	}
}
