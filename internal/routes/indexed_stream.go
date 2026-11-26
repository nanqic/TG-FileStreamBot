package routes

import (
	"EverythingSuckz/fsb/config"
	"EverythingSuckz/fsb/internal/mediaindex"
	"EverythingSuckz/fsb/internal/utils"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

func streamByFileName(index mediaindex.Index) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		filename := ctx.Param("filename")
		key := strings.TrimSuffix(filename, filepath.Ext(filename))
		message, ok := index[key]
		if !ok {
			ctx.String(http.StatusNotFound, "Video mapping not found")
			return
		}
		file, _, err := fetchFile(ctx, message)
		if err != nil {
			ctx.String(fileErrorStatus(err, http.StatusInternalServerError), "Failed to fetch file info from Telegram: "+err.Error())
			return
		}
		hash := utils.GetShortHash(utils.PackFile(file.FileName, file.FileSize, file.MimeType, file.ID))
		query := ctx.Request.URL.Query()
		query.Set("hash", hash)
		ctx.Redirect(http.StatusFound, indexedStreamPath(config.ValueOf.LogChannelID, key, message)+"?"+query.Encode())
	}
}

func indexedStreamPath(logChannelID int64, key string, message mediaindex.Message) string {
	if message.ChannelID == logChannelID {
		return "/stream/" + strconv.Itoa(message.MessageID)
	}
	return "/stream/index/" + key
}

func indexedStream(index mediaindex.Index) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		message, ok := index[ctx.Param("key")]
		if !ok {
			ctx.String(http.StatusNotFound, "Video mapping not found")
			return
		}
		streamMessage(ctx, message)
	}
}
