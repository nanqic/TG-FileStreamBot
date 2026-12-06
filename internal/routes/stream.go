package routes

import (
	"EverythingSuckz/fsb/config"
	"EverythingSuckz/fsb/internal/bot"
	"EverythingSuckz/fsb/internal/mediaindex"
	"EverythingSuckz/fsb/internal/playauth"
	"EverythingSuckz/fsb/internal/stream"
	"EverythingSuckz/fsb/internal/types"
	"EverythingSuckz/fsb/internal/utils"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/gotd/td/tg"
	range_parser "github.com/quantumsheep/range-parser"
	"go.uber.org/zap"

	"github.com/gin-gonic/gin"
)

var (
	log           = zap.NewNop()
	fetchFileFunc = fetchFile
)

func (e *allRoutes) LoadHome(r *Route) {
	log = e.log.Named("Stream")
	defer log.Info("Loaded stream route")
	msgHandler := getStreamRoute(r.PlayAuth)
	r.Engine.GET("/stream/:messageID", msgHandler)
	r.Engine.HEAD("/stream/:messageID", msgHandler)
	idxHandler := indexedStream(r.MediaIndex, r.PlayAuth)
	r.Engine.GET("/stream/index/:key", idxHandler)
	r.Engine.HEAD("/stream/index/:key", idxHandler)
	videoHandler := streamByFileName(r.MediaIndex, r.PlayAuth)
	r.Engine.GET("/v/:filename", videoHandler)
	r.Engine.HEAD("/v/:filename", videoHandler)
}

func getStreamRoute(playAuth *playauth.Authorizer) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		messageID, err := strconv.Atoi(ctx.Param("messageID"))
		if err != nil {
			http.Error(ctx.Writer, err.Error(), http.StatusBadRequest)
			return
		}
		streamMessage(ctx, mediaindex.Message{ChannelID: config.ValueOf.LogChannelID, MessageID: messageID}, playAuth)
	}
}

func streamMessage(ctx *gin.Context, message mediaindex.Message, playAuth *playauth.Authorizer) {
	if !playAuth.VerifyStreamRequest(ctx) {
		return
	}
	w := ctx.Writer
	authHash := ctx.Query("hash")
	if authHash == "" {
		http.Error(w, "missing hash param", http.StatusBadRequest)
		return
	}

	file, worker, err := utils.TimeFuncWithResult2(log, "FileFromMessage", func() (*types.File, *bot.Worker, error) {
		return fetchFileFunc(ctx, message)
	})
	if err != nil {
		http.Error(w, err.Error(), fileErrorStatus(err, http.StatusBadRequest))
		return
	}

	expectedHash := utils.PackFile(
		file.FileName,
		file.FileSize,
		file.MimeType,
		file.ID,
	)
	if !utils.CheckHash(authHash, expectedHash) {
		http.Error(w, "invalid hash", http.StatusBadRequest)
		return
	}

	serveFileStream(ctx, file, worker)
}

func serveFileStream(ctx *gin.Context, file *types.File, worker *bot.Worker) {
	w := ctx.Writer
	r := ctx.Request

	title := ctx.Query("title")
	var filename string
	disposition := "inline"
	if title != "" {
		disposition = "attachment"
		title = strings.ReplaceAll(title, "\"", "_")
		title = strings.ReplaceAll(title, "\r", "")
		title = strings.ReplaceAll(title, "\n", "")

		ext := path.Ext(file.FileName)
		if ext != "" && !strings.HasSuffix(strings.ToLower(title), strings.ToLower(ext)) {
			filename = title + ext
		} else {
			filename = title
		}
	} else {
		filename = file.FileName
		if ctx.Query("d") == "true" {
			disposition = "attachment"
		}
	}

	// for photo messages
	if file.FileSize == 0 {
		res, err := worker.Client.API().UploadGetFile(ctx, &tg.UploadGetFileRequest{
			Location: file.Location,
			Offset:   0,
			Limit:    1024 * 1024,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		result, ok := res.(*tg.UploadFile)
		if !ok {
			http.Error(w, "unexpected response", http.StatusInternalServerError)
			return
		}
		fileBytes := result.GetBytes()
		mimeType := file.MimeType
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		ctx.Header("ETag", fmt.Sprintf(`"%x-%x"`, uint64(file.ID), uint64(len(fileBytes))))
		ctx.Header("Content-Type", mimeType)
		ctx.Header("Content-Length", strconv.Itoa(len(fileBytes)))
		ctx.Header("Content-Disposition", fmt.Sprintf("%s; filename=\"%s\"", disposition, filename))
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		ctx.Data(http.StatusOK, mimeType, fileBytes)
		return
	}

	var start, end int64
	statusCode := http.StatusOK
	rangeHeader := r.Header.Get("Range")

	if rangeHeader == "" {
		start = 0
		end = file.FileSize - 1
	} else {
		ranges, err := range_parser.Parse(file.FileSize, rangeHeader)
		if err != nil {
			ctx.Header("Content-Range", fmt.Sprintf("bytes */%d", file.FileSize))
			http.Error(w, err.Error(), http.StatusRequestedRangeNotSatisfiable)
			return
		}
		start = ranges[0].Start
		end = ranges[0].End
		ctx.Header("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, file.FileSize))
		log.Debug("Content-Range", zap.Int64("start", start), zap.Int64("end", end), zap.Int64("fileSize", file.FileSize))
		statusCode = http.StatusPartialContent
	}

	contentLength := end - start + 1
	mimeType := file.MimeType

	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	ctx.Header("Accept-Ranges", "bytes")
	ctx.Header("ETag", fmt.Sprintf(`"%x-%x"`, uint64(file.ID), uint64(file.FileSize)))
	ctx.Header("Content-Type", mimeType)
	ctx.Header("Content-Length", strconv.FormatInt(contentLength, 10))
	ctx.Header("Content-Disposition", fmt.Sprintf("%s; filename=\"%s\"", disposition, filename))
	w.WriteHeader(statusCode)

	if r.Method != http.MethodHead {
		pipe, err := stream.NewStreamPipe(ctx, worker.Client, file.Location, start, end, log)
		if err != nil {
			log.Error("Failed to create stream pipe", zap.Error(err))
			return
		}
		defer pipe.Close()
		if _, err := io.CopyN(w, pipe, contentLength); err != nil {
			if !utils.IsClientDisconnectError(err) {
				log.Error("Error while copying stream", zap.Error(err))
			}
		}
	}
}

// fetchFile 取文件信息。遇到 Telegram 连接类错误（如 CONNECTION_NOT_INITED）时，
// 换下一个 worker 重试，直到所有 worker 都试过；其他错误直接返回。
func fetchFile(ctx context.Context, message mediaindex.Message) (*types.File, *bot.Worker, error) {
	attempts := len(bot.Workers.Bots)
	if attempts == 0 {
		return nil, nil, errors.New("no bot workers available")
	}
	var lastErr error
	for i := 0; i < attempts; i++ {
		worker := bot.GetNextWorker()
		file, err := utils.FileFromMessage(ctx, worker.Client, message.ChannelID, message.MessageID)
		if err == nil {
			return file, worker, nil
		}
		lastErr = err
		if !utils.IsTGConnectionError(err) || ctx.Err() != nil {
			break
		}
		log.Warn("Telegram connection error, trying next worker",
			zap.Int("workerID", worker.ID), zap.Int64("channelID", message.ChannelID), zap.Int("messageID", message.MessageID), zap.Error(err))
	}
	return nil, nil, lastErr
}

// fileErrorStatus 把取文件信息的错误映射成 HTTP 状态码。
func fileErrorStatus(err error, fallback int) int {
	switch {
	case errors.Is(err, utils.ErrFileDeleted):
		return http.StatusNotFound
	case utils.IsTGConnectionError(err):
		return http.StatusServiceUnavailable
	default:
		return fallback
	}
}
