package main

import (
	"EverythingSuckz/fsb/config"
	"EverythingSuckz/fsb/internal/bot"
	"EverythingSuckz/fsb/internal/cache"
	"EverythingSuckz/fsb/internal/mediaindex"
	"EverythingSuckz/fsb/internal/playauth"
	"EverythingSuckz/fsb/internal/routes"
	"EverythingSuckz/fsb/internal/traffic"
	"EverythingSuckz/fsb/internal/types"
	"EverythingSuckz/fsb/internal/utils"
	"fmt"
	"net/http"
	"time"

	"github.com/spf13/cobra"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

var runCmd = &cobra.Command{
	Use:                "run",
	Short:              "Run the bot with the given configuration.",
	DisableSuggestions: false,
	Run:                runApp,
}

var startTime time.Time = time.Now()

func runApp(cmd *cobra.Command, args []string) {
	// fsb.env / fsb.session / logs are resolved relative to the working directory.
	// If fsb.env isn't here but sits next to the binary, switch to that directory
	// so `/opt/fsb/fsb-linux-amd64 run` works from anywhere.
	workDir, workDirErr := utils.EnsureWorkDir()
	// initialize logger early so config loading is logged to file
	utils.InitLogger(false)
	if workDirErr != nil {
		utils.Logger.Sugar().Warnf("Failed to switch working directory: %v", workDirErr)
	} else if workDir != "" {
		utils.Logger.Sugar().Infof("fsb.env not found in current directory, switched to %s", workDir)
	}
	config.Load(utils.Logger, cmd)
	// reinitialize with correct dev mode
	utils.InitLogger(config.ValueOf.Dev)
	utils.InitSendPacer(time.Duration(config.ValueOf.SendDelayMs) * time.Millisecond)
	log := utils.Logger
	mainLogger := log.Named("Main")
	mainLogger.Info("Starting server")
	index, err := mediaindex.Load(config.ValueOf.VideoIndexFile)
	if err != nil {
		mainLogger.Fatal("Failed to load video index", zap.Error(err))
	}
	mainLogger.Info("Loaded video index", zap.String("file", config.ValueOf.VideoIndexFile), zap.Int("entries", len(index)))
	quota, err := traffic.NewQuota(log.Named("TrafficQuota"), config.ValueOf.TrafficMonthlyLimitGB,
		config.ValueOf.TrafficInterface, config.ValueOf.TrafficRedirectURL, config.ValueOf.Host)
	if err != nil {
		mainLogger.Fatal("Invalid traffic quota configuration", zap.Error(err))
	}
	quota.Start(cmd.Context())
	playAuth, err := playauth.New(log.Named("PlayAuth"), config.ValueOf.PlayHMACSecret,
		config.ValueOf.PlayAuthMode, config.ValueOf.PlayAuthExemptHosts, config.ValueOf.PlayAuthExemptSecret)
	if err != nil {
		mainLogger.Fatal("Invalid play auth configuration", zap.Error(err))
	}
	router := getRouter(log, index, quota, playAuth)

	mainBot, err := bot.StartClient(log)
	if err != nil {
		if utils.IsTGSessionResetError(err) {
			utils.RemoveSessionFiles(mainLogger)
		}
		log.Sugar().Fatalf("Failed to start main bot: %v", err)
	}
	cache.InitCache(log)
	workers, err := bot.StartWorkers(log)
	if err != nil {
		log.Sugar().Fatalf("Failed to start workers: %v", err)
	}
	workers.AddDefaultClient(mainBot, mainBot.Self)
	bot.StartUserBot(log)
	mainLogger.Info("Server started", zap.Int("port", config.ValueOf.Port))
	mainLogger.Info("File Stream Bot", zap.String("version", versionString))
	mainLogger.Sugar().Infof("Server is running at %s", config.ValueOf.Host)
	err = router.Run(fmt.Sprintf(":%d", config.ValueOf.Port))
	if err != nil {
		mainLogger.Sugar().Fatalf("Server failed to start: %v", err)
	}
}

func getRouter(log *zap.Logger, index mediaindex.Index, quota *traffic.Quota, playAuth *playauth.Authorizer) *gin.Engine {
	if config.ValueOf.Dev {
		gin.SetMode(gin.DebugMode)
	} else {
		gin.SetMode(gin.ReleaseMode)
	}
	router := gin.New()
	router.Use(
		gin.LoggerWithConfig(gin.LoggerConfig{
			SkipPaths: []string{"/_fsb/stream-gate", "/_fsb/traffic-quota"},
		}),
		gin.Recovery(),
		gin.ErrorLogger(),
	)
	router.GET("/", func(ctx *gin.Context) {
		ctx.JSON(http.StatusOK, types.RootResponse{
			Message: "Server is running.",
			Ok:      true,
			Uptime:  utils.TimeFormat(uint64(time.Since(startTime).Seconds())),
			Version: versionString,
		})
	})
	router.GET("/_fsb/traffic-quota", quota.Check)
	router.GET("/_fsb/stream-gate", playAuth.StreamGate(quota))
	routes.Load(log, router.Group("", playAuth.RedirectWithQuota(quota)), index, playAuth)
	return router
}
