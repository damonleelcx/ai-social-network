// Suki: one binary, several modes, so a deployment can scale the web tier and
// the workers independently.
//
//	synagent serve    web + workers in one process (development)
//	synagent web      the API
//	synagent worker   mission workers, turn workers, scheduler
//	synagent migrate  apply database migrations and exit
//	synagent mailcheck  prove the mail relay accepts our login without sending
//
// With SYN_READ_ONLY=true the API refuses every change and no workers run (see
// docs/play-china-relay.md); SYN_RELAY_URL sends Google and push through the US relay.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/damonleelcx/ai-social-network/internal/agent"
	"github.com/damonleelcx/ai-social-network/internal/auth"
	"github.com/damonleelcx/ai-social-network/internal/billing"
	"github.com/damonleelcx/ai-social-network/internal/chatstore"
	"github.com/damonleelcx/ai-social-network/internal/config"
	"github.com/damonleelcx/ai-social-network/internal/dating"
	"github.com/damonleelcx/ai-social-network/internal/db"
	"github.com/damonleelcx/ai-social-network/internal/edition"
	"github.com/damonleelcx/ai-social-network/internal/engine"
	"github.com/damonleelcx/ai-social-network/internal/externalauth"
	"github.com/damonleelcx/ai-social-network/internal/httpapi"
	"github.com/damonleelcx/ai-social-network/internal/llm"
	"github.com/damonleelcx/ai-social-network/internal/mail"
	"github.com/damonleelcx/ai-social-network/internal/notify"
	"github.com/damonleelcx/ai-social-network/internal/photostore"
	"github.com/damonleelcx/ai-social-network/internal/places"
	"github.com/damonleelcx/ai-social-network/internal/relay"
	"github.com/damonleelcx/ai-social-network/internal/scenes"
	"github.com/damonleelcx/ai-social-network/internal/translate"
	"github.com/damonleelcx/ai-social-network/internal/tts"
	"github.com/damonleelcx/ai-social-network/internal/verify"
	"github.com/damonleelcx/ai-social-network/internal/workflows"
)

func main() {
	mode := "serve"
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(mode); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(mode string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	// Google, Expo and (on the China copy) email: directly or through the US relay.
	outbound, err := outboundClient(cfg)
	if err != nil {
		return err
	}
	var mailer mail.Mailer = mail.Log{}
	switch {
	case cfg.MailViaRelay:
		// The relay hands it to the AWS cluster's mail server, from the support address.
		mailer = &relay.Mailer{Client: outbound, URL: cfg.RelayURL + relay.PathMail}
	case cfg.MailEnabled():
		mailer = &mail.SMTP{Host: cfg.SMTPHost, Port: cfg.SMTPPort, User: cfg.SMTPUser, Pass: cfg.SMTPPass, From: cfg.SMTPFrom, ReplyTo: cfg.SMTPReplyTo}
	default:
		slog.Warn("MAIL_DISABLED: emails are logged, not sent")
	}
	if mode == "mailcheck" {
		s, ok := mailer.(*mail.SMTP)
		if !ok {
			return errors.New("mail relay is not configured")
		}
		return s.Check(ctx)
	}
	if cfg.Region == "cn" {
		// The China copy: accounts made before editions were recorded came from the mini program,
		// so they are the China edition (finding company). Each account's edition decides Suki's
		// persona and wording for it; each request's, the pages and payments (internal/edition).
		edition.AccountDefault = edition.China
	}
	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		return err
	}
	if mode == "migrate" {
		slog.Info("migrations applied")
		return nil
	}
	chats, err := chatstore.Open(ctx, cfg.MongoURL, cfg.MongoDB)
	if err != nil {
		return err
	}
	defer chats.Close(context.Background())
	var photos photostore.Store
	if cfg.S3Bucket != "" {
		if photos, err = photostore.NewS3(ctx, cfg.S3Bucket, cfg.S3Region, cfg.S3Endpoint); err != nil {
			return err
		}
	} else {
		slog.Warn("PHOTOS_ON_DISK: development only", "dir", cfg.PhotoDir)
		photos = &photostore.Disk{Dir: cfg.PhotoDir}
	}
	if err := photos.Check(ctx); err != nil {
		return fmt.Errorf("photo store: %w", err)
	}

	store := &engine.Store{Pool: pool, Conversations: chats}
	client := llm.New(cfg.LLMBaseURL, cfg.LLMAPIKey)
	client.Fallback = map[string]string{cfg.LLMModel: cfg.LLMFastModel}
	model := &engine.Model{Client: client, Store: store, AccountDailyTokens: cfg.AccountDailyTokens, DeploymentDailyTokens: cfg.DeploymentDailyTokens}
	plc := &places.Client{Pool: pool, NominatimURL: cfg.NominatimURL, OverpassURL: cfg.OverpassURL, PhotonURL: cfg.PhotonURL}
	svc := &dating.Service{Pool: pool, Chats: chats, DateMinLead: cfg.DateMinLead}
	// Pictures for plans and trips, drawn by the same provider's image model and kept for reuse.
	var scn *scenes.Service
	imageKey := cfg.ImageKey
	// Pictures from the chat model's own host (Hunyuan on TokenHub, for the China copy) take
	// the chat key, whatever SYN_IMAGE_KEY holds.
	if imageKey == "" || sameHost(cfg.ImageURL, cfg.LLMBaseURL) {
		imageKey = cfg.LLMAPIKey
	}
	if imageURL := cfg.ImageURL; imageURL != "off" && imageKey != "" {
		if imageURL == "" {
			imageURL = strings.Replace(cfg.LLMBaseURL, "/compatible-mode/v1", "/api/v1/services/aigc/multimodal-generation/generation", 1)
		}
		scn = &scenes.Service{Pool: pool, Photos: photos, Model: model, FastLLM: cfg.LLMFastModel, ImageModel: cfg.ImageModel,
			ImageURL: imageURL, ImageKey: imageKey, DailyCap: cfg.SceneDailyCap}
		svc.Scenes = scn
	}
	bill := &billing.Service{Pool: pool, StripeKey: cfg.StripeSecretKey, WebhookSecret: cfg.StripeWebhookSecret, PublicOrigin: cfg.PublicOrigin}
	bill.Rewards = &cfg.Rewards
	if wc, err := billing.NewWeChat(cfg.WeChat); err != nil {
		// Half-configured payments stay off, and shouldn't take the server down.
		slog.Error("wechat pay is off", "err", err)
	} else {
		bill.WeChat = wc
	}
	if xp, err := billing.NewXPay(cfg.WeChat.AppID, cfg.WeChat.AppSecret, cfg.XPay); err != nil {
		slog.Error("wechat virtual payment is off", "err", err)
	} else {
		bill.XPay = xp
	}
	if gp, err := billing.NewGooglePlay(cfg.GooglePlayPackage, cfg.GooglePlayServiceAccount); err != nil {
		slog.Error("google play billing is off", "err", err)
	} else if gp != nil {
		gp.APIURL, gp.TokenURL, gp.HTTP = cfg.GooglePlayAPIURL, cfg.GoogleTokenURL, outbound
		bill.Google = gp
	}
	workflows.Init(&workflows.Deps{Billing: bill, Pool: pool, Store: store, Model: model, Chats: chats, Photos: photos, Places: plc, Dating: svc,
		FastModel: cfg.LLMFastModel, PhotoAutoApprove: cfg.PhotoAutoApprove, DebriefDelay: cfg.DebriefDelay})

	var wg sync.WaitGroup
	if cfg.ReadOnly && (mode == "serve" || mode == "worker") {
		// Workers write (Suki's replies, reminders, push): none run while accounts move away.
		slog.Warn("READ_ONLY: workers are not started")
	} else if mode == "serve" || mode == "worker" {
		startWorkers(ctx, &wg, cfg, store, model, chats, svc, bill, mailer, outbound)
		if scn != nil {
			go scn.Backfill(ctx)
		}
	}
	if mode == "serve" || mode == "web" {
		hub := httpapi.NewHub()
		a := &auth.Service{Pool: pool, Mailer: mailer, PublicOrigin: cfg.PublicOrigin, SessionTTL: cfg.SessionTTL, AdminEmails: cfg.AdminEmails, TokenPrefix: httpapi.TokenPrefix(cfg.Region)}
		srv := &httpapi.Server{Pool: pool, Auth: a, Chats: chats, Photos: photos, Places: plc, Dating: svc, Hub: hub, Billing: bill,
			ICPFooter: httpapi.ICPFooter(cfg.ICPBeian, cfg.ICPLicence), Region: cfg.Region, ReadOnly: cfg.ReadOnly}
		if cfg.ReadOnly {
			slog.Warn("READ_ONLY: every change is refused")
		}
		if cfg.GoogleClientID != "" {
			srv.GoogleLogin = &externalauth.Google{ClientID: cfg.GoogleClientID, CertsURL: cfg.GoogleCertsURL, HTTP: outbound}
		}
		if cfg.WeChat.AppID != "" && cfg.WeChat.AppSecret != "" {
			srv.WeChatLogin = &externalauth.WeChat{AppID: cfg.WeChat.AppID, AppSecret: cfg.WeChat.AppSecret}
		}
		if cfg.PeerURL != "" {
			peer, err := httpapi.NewPeer(cfg.Region, cfg.PeerURL, cfg.PeerSecret)
			if err != nil {
				return err
			}
			srv.Peer = peer
		}
		a.BeforeDelete = srv.BeforeDelete
		srv.SpeechDailyChars = cfg.TTSDailyChars
		srv.Translator = &translate.Service{Pool: pool, Model: model, LLM: cfg.LLMFastModel}
		srv.Scenes = scn
		srv.Verifier = &verify.Service{Pool: pool, Photos: photos, Model: model, LLM: cfg.LLMFastModel}
		srv.Model = model
		srv.FastLLM = cfg.LLMFastModel
		ttsKey := cfg.TTSAPIKey
		if cfg.TTSProvider == "tenlai" {
			// Tencent's voice is on TokenHub, with the chat model, under the same key.
			ttsKey = cfg.LLMAPIKey
		}
		if ttsKey != "" && cfg.TTSVoiceID != "" {
			var voice tts.Synthesizer
			var err error
			switch cfg.TTSProvider {
			case "tenlai":
				voice, err = tts.NewTenlai("", ttsKey, cfg.TTSModel, cfg.TTSVoiceID)
			case "cosyvoice":
				voice, err = tts.NewCosyVoice("", cfg.TTSAPIKey, cfg.TTSModel, cfg.TTSVoiceID)
			default:
				voice, err = tts.NewFish("", cfg.TTSAPIKey, cfg.TTSVoiceID, cfg.TTSModel)
			}
			if err != nil {
				return err
			}
			srv.Speech = tts.NewService(voice, 256)
		} else {
			slog.Warn("VOICE_DISABLED: no voice configured")
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			engine.Listen(ctx, pool, nil, hub.Publish)
		}()
		httpSrv := &http.Server{Addr: cfg.Addr, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
		go func() {
			<-ctx.Done()
			c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			_ = httpSrv.Shutdown(c)
		}()
		slog.Info("listening", "addr", cfg.Addr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	<-ctx.Done()
	wg.Wait()
	return nil
}

// outboundClient makes the calls to Google and Expo. With a relay configured it signs the
// ones addressed to the relay, and only those.
func outboundClient(cfg config.Config) (*http.Client, error) {
	if cfg.RelayURL == "" {
		return &http.Client{Timeout: 15 * time.Second}, nil
	}
	slog.Info("google and push go through the relay", "relay", cfg.RelayURL)
	return relay.NewClient(cfg.RelayURL, cfg.RelaySecret, 15*time.Second)
}

func startWorkers(ctx context.Context, wg *sync.WaitGroup, cfg config.Config, store *engine.Store, model *engine.Model, chats *chatstore.Store, svc *dating.Service, bill *billing.Service, mailer mail.Mailer, outbound *http.Client) {
	wake := make(chan struct{}, 16)
	turnWake := make(chan struct{}, 16)
	spawn := func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f()
		}()
	}
	spawn(func() { engine.Listen(ctx, store.Pool, wake, nil) })
	spawn(func() { listenTurns(ctx, store, turnWake) })
	planner := &engine.Planner{Store: store, Model: model, LLM: cfg.LLMModel}
	for i := 0; i < cfg.WorkerCount; i++ {
		w := &engine.Worker{ID: engine.NewWorkerID(), Store: store, Model: model, Planner: planner, LLM: cfg.LLMModel, Mailer: mailer, Lease: cfg.LeaseDuration, Wake: wake}
		spawn(func() { w.Run(ctx) })
	}
	for i := 0; i < cfg.TurnWorkers; i++ {
		r := &agent.Runner{ID: engine.NewWorkerID(), Pool: store.Pool, Chats: chats, Model: model, Dating: svc, LLM: cfg.LLMModel, FastLLM: cfg.LLMFastModel, Lease: cfg.TurnLease, Wake: turnWake, Billing: bill}
		spawn(func() { r.Run(ctx) })
	}
	sched := &engine.Scheduler{Store: store, Model: model, FastLLM: cfg.LLMFastModel, Mailer: mailer, PublicOrigin: cfg.PublicOrigin, Cron: workflows.Cron}
	spawn(func() { sched.Run(ctx) })
	// Turn leases and push run on every worker pod: both are safe to run twice.
	spawn(func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := agent.ReclaimExpired(ctx, store.Pool); err != nil && ctx.Err() == nil {
					slog.Error("reclaim turns", "err", err)
				}
				notify.PushDue(ctx, store.Pool, cfg.ExpoPushURL, outbound)
			}
		}
	})
}

// listenTurns wakes turn workers as soon as a message arrives.
func listenTurns(ctx context.Context, store *engine.Store, wake chan<- struct{}) {
	for ctx.Err() == nil {
		conn, err := store.Pool.Acquire(ctx)
		if err != nil {
			time.Sleep(time.Second)
			continue
		}
		if _, err = conn.Exec(ctx, `LISTEN syn_turn`); err == nil {
			for {
				if _, err = conn.Conn().WaitForNotification(ctx); err != nil {
					break
				}
				select {
				case wake <- struct{}{}:
				default:
				}
			}
		}
		conn.Release()
		if ctx.Err() == nil {
			time.Sleep(time.Second)
		}
	}
}

// sameHost reports whether two URLs name the same host. An empty or unparsable one never does.
func sameHost(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	return err1 == nil && err2 == nil && ua.Host != "" && ua.Host == ub.Host
}
