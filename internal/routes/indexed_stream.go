package routes

import (
	"EverythingSuckz/fsb/internal/bot"
	"EverythingSuckz/fsb/internal/mediaindex"
	"EverythingSuckz/fsb/internal/playauth"
	"EverythingSuckz/fsb/internal/types"
	"EverythingSuckz/fsb/internal/utils"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/gin-gonic/gin"
)

func streamByFileName(index mediaindex.Index, playAuth *playauth.Authorizer) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		filename := ctx.Param("filename")
		key := strings.TrimSuffix(filename, filepath.Ext(filename))
		if _, ok := playAuth.VerifyVideoRequest(ctx, key); !ok {
			return
		}
		message, ok := index[key]
		if !ok {
			ctx.String(http.StatusNotFound, "Video mapping not found")
			return
		}
		file, worker, err := utils.TimeFuncWithResult2(log, "FileFromMessage", func() (*types.File, *bot.Worker, error) {
			return fetchFileFunc(ctx, message)
		})
		if err != nil {
			ctx.String(fileErrorStatus(err, http.StatusInternalServerError), "Failed to fetch file info from Telegram: "+err.Error())
			return
		}
		serveFileStream(ctx, file, worker)
	}
}

func indexedStream(index mediaindex.Index, playAuth *playauth.Authorizer) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		message, ok := index[ctx.Param("key")]
		if !ok {
			ctx.String(http.StatusNotFound, "Video mapping not found")
			return
		}
		streamMessage(ctx, message, playAuth)
	}
}
