package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/celestix/gotgproto"
	"github.com/celestix/gotgproto/sessionMaker"
	"github.com/glebarez/sqlite"
	"github.com/gotd/td/tg"
	"github.com/joho/godotenv"
)

const (
	channelIDOffset int64 = 1_000_000_000_000
	partSizeBytes   int64 = 512 * 1024
	bigFileLimit    int64 = 10 * 1024 * 1024
	checkpointTTL         = 12 * time.Hour
)

var (
	validKeyRe  = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	floodWaitRe = regexp.MustCompile(`FLOOD_WAIT_(\d+)`)
)

var mimeByExt = map[string]string{
	".mp4":  "video/mp4",
	".mkv":  "video/x-matroska",
	".mov":  "video/quicktime",
	".webm": "video/webm",
	".mp3":  "audio/mpeg",
	".m4a":  "audio/mp4",
	".flac": "audio/flac",
	".opus": "audio/opus",
	".ogg":  "audio/ogg",
}

type uploadItem struct {
	Path        string
	Name        string
	Key         string
	Size        int64
	ModTimeUnix int64
	Mime        string
}

type fileCheckpoint struct {
	FileID      int64 `json:"file_id"`
	Size        int64 `json:"size"`
	ModTimeUnix int64 `json:"mtime_unix"`
	TotalParts  int   `json:"total_parts"`
	DoneParts   []int `json:"done_parts"`
	UpdatedAt   int64 `json:"updated_at"`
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

func connectWithTimeout(apiID int, apiHash, botToken, sessionPath string, timeout time.Duration) (*gotgproto.Client, error) {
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
				Session:          sessionMaker.SqlSession(sqlite.Open(sessionPath)),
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

func loadJSONFile[T any](path string) (map[string]T, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return make(map[string]T), nil
		}
		return nil, err
	}
	raw = bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf})
	var data map[string]T
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	if data == nil {
		data = make(map[string]T)
	}
	return data, nil
}

func saveJSONFile(path string, data any) error {
	out, err := json.MarshalIndent(data, "", "  ")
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

func randomInt64() (int64, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0, err
	}
	return int64(binary.LittleEndian.Uint64(b[:]) & 0x7fffffffffffffff), nil
}

func extractMsgID(updates tg.UpdatesClass) (int, error) {
	inspect := func(list []tg.UpdateClass) int {
		for _, u := range list {
			if m, ok := u.(*tg.UpdateMessageID); ok && m.ID > 0 {
				return m.ID
			}
		}
		for _, u := range list {
			if m, ok := u.(*tg.UpdateNewChannelMessage); ok {
				if msg, ok := m.Message.(*tg.Message); ok && msg.ID > 0 {
					return msg.ID
				}
			}
			if m, ok := u.(*tg.UpdateNewMessage); ok {
				if msg, ok := m.Message.(*tg.Message); ok && msg.ID > 0 {
					return msg.ID
				}
			}
		}
		return 0
	}

	switch u := updates.(type) {
	case *tg.Updates:
		if id := inspect(u.Updates); id > 0 {
			return id, nil
		}
	case *tg.UpdatesCombined:
		if id := inspect(u.Updates); id > 0 {
			return id, nil
		}
	case *tg.UpdateShortSentMessage:
		if u.ID > 0 {
			return u.ID, nil
		}
	}
	return 0, fmt.Errorf("could not extract message ID from %T", updates)
}

func logMsg(format string, args ...any) {
	ts := time.Now().Format("2006-01-02 15:04:05")
	fmt.Printf("[%s] "+format+"\n", append([]any{ts}, args...)...)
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

func buildCheckpoint(key string, item uploadItem, state map[string]fileCheckpoint) (fileCheckpoint, map[int]bool, error) {
	totalParts := int((item.Size + partSizeBytes - 1) / partSizeBytes)
	if totalParts == 0 {
		totalParts = 1
	}
	if cp, ok := state[key]; ok {
		age := time.Since(time.Unix(cp.UpdatedAt, 0))
		if cp.FileID != 0 && cp.Size == item.Size && cp.ModTimeUnix == item.ModTimeUnix && cp.TotalParts == totalParts && age < checkpointTTL {
			done := make(map[int]bool, len(cp.DoneParts))
			for _, p := range cp.DoneParts {
				if p >= 0 && p < totalParts {
					done[p] = true
				}
			}
			return cp, done, nil
		}
	}
	fid, err := randomInt64()
	if err != nil {
		return fileCheckpoint{}, nil, err
	}
	cp := fileCheckpoint{
		FileID:      fid,
		Size:        item.Size,
		ModTimeUnix: item.ModTimeUnix,
		TotalParts:  totalParts,
		UpdatedAt:   time.Now().Unix(),
	}
	return cp, make(map[int]bool), nil
}

func flushCheckpoint(statePath string, state map[string]fileCheckpoint, key string, cp fileCheckpoint, done map[int]bool) error {
	parts := make([]int, 0, len(done))
	for p := range done {
		parts = append(parts, p)
	}
	sort.Ints(parts)
	cp.DoneParts = parts
	cp.UpdatedAt = time.Now().Unix()
	state[key] = cp
	return saveJSONFile(statePath, state)
}

func uploadPartWithRetry(
	ctx context.Context,
	api *tg.Client,
	isBig bool,
	fileID int64,
	partIdx int,
	totalParts int,
	chunk []byte,
	maxRetries int,
) error {
	backoffs := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 15 * time.Second, 20 * time.Second, 30 * time.Second}
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		partCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		var ok bool
		var err error
		if isBig {
			ok, err = api.UploadSaveBigFilePart(partCtx, &tg.UploadSaveBigFilePartRequest{
				FileID:         fileID,
				FilePart:       partIdx,
				FileTotalParts: totalParts,
				Bytes:          chunk,
			})
		} else {
			ok, err = api.UploadSaveFilePart(partCtx, &tg.UploadSaveFilePartRequest{
				FileID:   fileID,
				FilePart: partIdx,
				Bytes:    chunk,
			})
		}
		cancel()
		if err == nil && ok {
			return nil
		}
		if err == nil {
			err = errors.New("save file part returned false")
		}
		lastErr = err
		if attempt == maxRetries {
			break
		}
		waitDur := backoffs[len(backoffs)-1]
		if attempt < len(backoffs) {
			waitDur = backoffs[attempt]
		}
		if fwSec, isFlood := floodWaitSeconds(err); isFlood {
			waitDur = time.Duration(fwSec+1) * time.Second
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(waitDur):
		}
	}
	return fmt.Errorf("part %d failed after %d retries: %w", partIdx, maxRetries+1, lastErr)
}

func uploadPartsRound(
	parentCtx context.Context,
	client *gotgproto.Client,
	item uploadItem,
	cp *fileCheckpoint,
	done map[int]bool,
	statePath string,
	state map[string]fileCheckpoint,
	threads int,
	partRetries int,
) error {
	pending := make([]int, 0, cp.TotalParts-len(done))
	for p := 0; p < cp.TotalParts; p++ {
		if !done[p] {
			pending = append(pending, p)
		}
	}
	if len(pending) == 0 {
		return nil
	}

	f, err := os.Open(item.Path)
	if err != nil {
		return err
	}
	defer f.Close()

	isBig := item.Size > bigFileLimit
	roundCtx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	jobs := make(chan int, len(pending))
	for _, p := range pending {
		jobs <- p
	}
	close(jobs)

	var readMu sync.Mutex
	var stateMu sync.Mutex
	var errOnce sync.Once
	var firstErr error
	var newlyDone int
	var sessionBytes int64
	started := time.Now()
	lastLog := started

	var wg sync.WaitGroup
	workers := threads
	if workers > len(pending) {
		workers = len(pending)
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for partIdx := range jobs {
				if roundCtx.Err() != nil {
					return
				}
				offset := int64(partIdx) * partSizeBytes
				length := partSizeBytes
				if offset+length > item.Size {
					length = item.Size - offset
				}
				buf := make([]byte, length)
				readMu.Lock()
				_, readErr := f.ReadAt(buf, offset)
				readMu.Unlock()
				if readErr != nil {
					errOnce.Do(func() {
						firstErr = fmt.Errorf("read part %d: %w", partIdx, readErr)
						cancel()
					})
					return
				}

				if err := uploadPartWithRetry(roundCtx, client.API(), isBig, cp.FileID, partIdx, cp.TotalParts, buf, partRetries); err != nil {
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					return
				}

				stateMu.Lock()
				done[partIdx] = true
				newlyDone++
				sessionBytes += length
				now := time.Now()
				shouldFlush := newlyDone%10 == 0 || len(done) == cp.TotalParts
				if shouldFlush {
					if err := flushCheckpoint(statePath, state, item.Key, *cp, done); err != nil {
						logMsg("WARN save state failed: %v", err)
					}
				}
				if now.Sub(lastLog) >= 15*time.Second || len(done) == cp.TotalParts {
					lastLog = now
					uploadedBytes := int64(len(done)) * partSizeBytes
					if uploadedBytes > item.Size {
						uploadedBytes = item.Size
					}
					pct := float64(len(done)) * 100 / float64(cp.TotalParts)
					elapsed := now.Sub(started).Seconds()
					if elapsed < 0.001 {
						elapsed = 0.001
					}
					speedMBs := float64(sessionBytes) / (1024 * 1024) / elapsed
					logMsg("  %s: %.1f%% (%d/%d parts, %.1f / %.1f MiB, %.2f MiB/s)",
						item.Name, pct, len(done), cp.TotalParts,
						float64(uploadedBytes)/(1024*1024), float64(item.Size)/(1024*1024), speedMBs)
				}
				stateMu.Unlock()
			}
		}()
	}
	wg.Wait()

	stateMu.Lock()
	if err := flushCheckpoint(statePath, state, item.Key, *cp, done); err != nil {
		logMsg("WARN final flush state failed: %v", err)
	}
	stateMu.Unlock()
	return firstErr
}

func sendUploadedMedia(ctx context.Context, client *gotgproto.Client, peer *tg.InputPeerChannel, item uploadItem, cp fileCheckpoint) (int, error) {
	var inputFile tg.InputFileClass
	if item.Size > bigFileLimit {
		inputFile = &tg.InputFileBig{
			ID:    cp.FileID,
			Parts: cp.TotalParts,
			Name:  item.Name,
		}
	} else {
		inputFile = &tg.InputFile{
			ID:    cp.FileID,
			Parts: cp.TotalParts,
			Name:  item.Name,
		}
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		randID, err := randomInt64()
		if err != nil {
			return 0, err
		}
		sendCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
		updates, err := client.API().MessagesSendMedia(sendCtx, &tg.MessagesSendMediaRequest{
			Peer: peer,
			Media: &tg.InputMediaUploadedDocument{
				ForceFile: true,
				File:      inputFile,
				MimeType:  item.Mime,
				Attributes: []tg.DocumentAttributeClass{
					&tg.DocumentAttributeFilename{FileName: item.Name},
				},
			},
			RandomID: randID,
		})
		cancel()
		if err == nil {
			return extractMsgID(updates)
		}
		lastErr = err
		if strings.Contains(err.Error(), "FILE_PART") {
			return 0, err
		}
		if fwSec, isFlood := floodWaitSeconds(err); isFlood {
			time.Sleep(time.Duration(fwSec+1) * time.Second)
		} else {
			time.Sleep(5 * time.Second)
		}
	}
	return 0, lastErr
}

func main() {
	envFile := flag.String("env", "fsb.env", "Path to .env file with API_ID, API_HASH, BOT_TOKEN")
	dirPath := flag.String("dir", "", "Directory containing media files to upload")
	chatIDStr := flag.String("chat-id", "", "Target supergroup/channel chat_id (e.g. -1003976780065)")
	indexFile := flag.String("index", "video-index.json", "Path to video-index.json")
	sessionFile := flag.String("session", "upload.session", "Dedicated SQLite session file for MTProto uploader")
	stateFile := flag.String("state", "upload-state.json", "Checkpoint file for intra-file chunk resume")
	threads := flag.Int("threads", 4, "Parallel upload threads per file")
	intervalSec := flag.Float64("interval", 3.5, "Seconds to wait between sending messages")
	partRetries := flag.Int("part-retries", 6, "Retries per 512KB part before triggering reconnect")
	reconnects := flag.Int("reconnects", 5, "Max MTProto reconnect/resume attempts per file")
	connectTimeout := flag.Duration("connect-timeout", 30*time.Second, "Timeout for MTProto bot connection")
	flag.Parse()

	if strings.TrimSpace(*dirPath) == "" || strings.TrimSpace(*chatIDStr) == "" {
		fmt.Fprintln(os.Stderr, "--dir and --chat-id are required")
		os.Exit(1)
	}
	if *threads < 1 {
		*threads = 1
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

	index, err := loadJSONFile[map[string]int](*indexFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load index %s failed: %v\n", *indexFile, err)
		os.Exit(1)
	}
	existingKeys := make(map[string]string)
	for gid, group := range index {
		for k := range group {
			existingKeys[k] = gid
		}
	}
	if index[*chatIDStr] == nil {
		index[*chatIDStr] = make(map[string]int)
	}

	state, err := loadJSONFile[fileCheckpoint](*stateFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load state %s failed: %v\n", *stateFile, err)
		os.Exit(1)
	}

	entries, err := os.ReadDir(*dirPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read dir %s failed: %v\n", *dirPath, err)
		os.Exit(1)
	}

	var queue []uploadItem
	skipped := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		ext := strings.ToLower(filepath.Ext(name))
		mimeType, ok := mimeByExt[ext]
		if !ok {
			continue
		}
		key := strings.TrimSuffix(name, filepath.Ext(name))
		if !validKeyRe.MatchString(key) {
			logMsg("SKIP invalid key %q (%s)", key, name)
			skipped++
			continue
		}
		if gid, exists := existingKeys[key]; exists {
			logMsg("SKIP already indexed %s in %s", key, gid)
			skipped++
			continue
		}
		info, err := e.Info()
		if err != nil {
			fmt.Fprintf(os.Stderr, "stat %s failed: %v\n", name, err)
			os.Exit(1)
		}
		queue = append(queue, uploadItem{
			Path:        filepath.Join(*dirPath, name),
			Name:        name,
			Key:         key,
			Size:        info.Size(),
			ModTimeUnix: info.ModTime().Unix(),
			Mime:        mimeType,
		})
	}

	sort.Slice(queue, func(i, j int) bool {
		if queue[i].Size != queue[j].Size {
			return queue[i].Size < queue[j].Size
		}
		return queue[i].Name < queue[j].Name
	})

	logMsg("Found %d to upload (skipped %d) -> chat=%s, threads=%d, session=%s",
		len(queue), skipped, *chatIDStr, *threads, *sessionFile)
	if len(queue) == 0 {
		logMsg("Nothing to upload.")
		return
	}

	connect := func() (*gotgproto.Client, *tg.InputPeerChannel, error) {
		logMsg("Connecting via MTProto...")
		c, err := connectWithTimeout(apiID, apiHash, botToken, *sessionFile, *connectTimeout)
		if err != nil {
			return nil, nil, err
		}
		logMsg("Connected as @%s", c.Self.Username)
		rCtx, rCancel := context.WithTimeout(context.Background(), 30*time.Second)
		inCh, err := resolveChannel(rCtx, c, channelID)
		rCancel()
		if err != nil {
			c.Stop()
			return nil, nil, err
		}
		return c, &tg.InputPeerChannel{
			ChannelID:  inCh.ChannelID,
			AccessHash: inCh.AccessHash,
		}, nil
	}

	client, peer, err := connect()
	if err != nil {
		fmt.Fprintf(os.Stderr, "initial connect failed: %v\n", err)
		os.Exit(1)
	}
	defer func() {
		if client != nil {
			client.Stop()
		}
	}()

	ctx := context.Background()
	for idx, item := range queue {
		t0 := time.Now()
		cp, done, err := buildCheckpoint(item.Key, item, state)
		if err != nil {
			fmt.Fprintf(os.Stderr, "checkpoint init %s failed: %v\n", item.Name, err)
			os.Exit(1)
		}
		if len(done) > 0 {
			logMsg("[%d/%d] Resuming %s (%.2f MiB): %d/%d parts already uploaded",
				idx+1, len(queue), item.Name, float64(item.Size)/(1024*1024), len(done), cp.TotalParts)
		} else {
			logMsg("[%d/%d] Uploading %s (%.2f MiB, %d parts)...",
				idx+1, len(queue), item.Name, float64(item.Size)/(1024*1024), cp.TotalParts)
		}

		clearedAndRetried := false
		for round := 0; ; round++ {
			err = uploadPartsRound(ctx, client, item, &cp, done, *stateFile, state, *threads, *partRetries)
			if err == nil {
				msgID, sendErr := sendUploadedMedia(ctx, client, peer, item, cp)
				if sendErr == nil {
					index[*chatIDStr][item.Key] = msgID
					if saveErr := saveJSONFile(*indexFile, index); saveErr != nil {
						fmt.Fprintf(os.Stderr, "saveIndex after %s (msg_id=%d) failed: %v\n", item.Name, msgID, saveErr)
						os.Exit(1)
					}
					delete(state, item.Key)
					if saveErr := saveJSONFile(*stateFile, state); saveErr != nil {
						logMsg("WARN clean state failed: %v", saveErr)
					}
					elapsed := time.Since(t0).Seconds()
					logMsg("[%d/%d] OK %s -> chat %s, msg %d (%.1fs)",
						idx+1, len(queue), item.Key, *chatIDStr, msgID, elapsed)
					break
				}
				if strings.Contains(sendErr.Error(), "FILE_PART") && !clearedAndRetried {
					logMsg("WARN %s sendMedia reported %v -> resetting checkpoint and restarting file", item.Name, sendErr)
					clearedAndRetried = true
					delete(state, item.Key)
					cp, done, err = buildCheckpoint(item.Key, item, state)
					if err != nil {
						fmt.Fprintf(os.Stderr, "reset checkpoint %s failed: %v\n", item.Name, err)
						os.Exit(1)
					}
					continue
				}
				err = sendErr
			}

			if round >= *reconnects {
				fmt.Fprintf(os.Stderr, "upload %s failed after %d reconnects: %v\n", item.Name, *reconnects, err)
				os.Exit(1)
			}
			logMsg("WARN %s interrupted (%v) -> reconnecting (%d/%d) and resuming from %d/%d parts...",
				item.Name, err, round+1, *reconnects, len(done), cp.TotalParts)
			client.Stop()
			client = nil
			time.Sleep(5 * time.Second)
			client, peer, err = connect()
			if err != nil {
				fmt.Fprintf(os.Stderr, "reconnect failed: %v\n", err)
				os.Exit(1)
			}
		}

		if idx+1 < len(queue) && *intervalSec > 0 {
			time.Sleep(time.Duration(*intervalSec * float64(time.Second)))
		}
	}

	logMsg("All %d file(s) uploaded and indexed.", len(queue))
}
