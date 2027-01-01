// Command playfabd implements OpenPak's supported PlayFab title APIs. nx-baas
// forwards console HTTP here after terminating TLS; Nintendo verification
// remains on nx-baas's authenticated internal listener.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	emit "github.com/openpak/rewards-emit"

	"openpak/playfab/internal/httplog"
	"openpak/playfab/internal/party"
	"openpak/playfab/internal/routing"
)

func xblInternalKey(fallback string) string {
	for _, k := range []string{"XBL_INTERNAL_KEY", "WEBSITE_INTERNAL_KEY"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return fallback
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func main() {
	addr := flag.String("addr", env("PLAYFAB_HTTP_ADDR", ":22650"), "PlayFab HTTP address")
	health := flag.String("health-addr", env("PLAYFAB_HEALTH_ADDR", ":22651"), "internal health address")
	dir := flag.String("state", env("PLAYFAB_STATE_DIR", "/app/state"), "legacy state directory: playfab.json found here is imported into Postgres once (file kept)")
	dbURL := flag.String("database-url", os.Getenv("PLAYFAB_DATABASE_URL"), "Postgres URL (env PLAYFAB_DATABASE_URL)")
	qosAddr := flag.String("qos-addr", os.Getenv("PLAYFAB_QOS_ADDR"), "optional Party UDP beacon address (port 3075)")
	qosHost := flag.String("qos-host", os.Getenv("PLAYFAB_QOS_HOST"), "reachable IPv4 address of the Party beacon")
	partyAddr := flag.String("party-addr", os.Getenv("PLAYFAB_PARTY_ADDR"), "optional PlayFab Party DTLS/XRNM relay UDP address (e.g. :22653)")
	partyHost := flag.String("party-host", os.Getenv("PLAYFAB_PARTY_HOST"), "reachable hostname or IPv4 of the PlayFab Party relay")
	partyCertDir := flag.String("party-cert-dir", env("PLAYFAB_PARTY_CERT_DIR", ""), "optional directory to persist self-signed Party DTLS cert")
	flag.Parse()
	key := env("NX_INTERNAL_KEY", os.Getenv("OPENPAK_INTERNAL_KEY"))
	if key == "" {
		log.Fatal("[playfab] NX_INTERNAL_KEY is required")
	}
	dbCtx, dbCancel := context.WithTimeout(context.Background(), 20*time.Second)
	state, err := openStore(dbCtx, *dbURL, *dir)
	dbCancel()
	if err != nil {
		log.Fatalf("[playfab] state: %v", err)
	}
	defer state.close()
	log.Printf("[playfab] state in Postgres (%d title players)", state.count())
	s := &server{
		state:          state,
		ids:            newIdentityClient(env("NX_INTERNAL_URL", "http://127.0.0.1:20070"), key),
		xbl:            newXBLClient(os.Getenv("XBL_INTERNAL_URL"), xblInternalKey(key)),
		now:            time.Now,
		rooms:          newGameRoomStore(),
		titles:         defaultTitles(),
		rewards:        rewardsFromEnv(),
		bedrockServers: bedrockServersFromEnv(),
	}
	if u := os.Getenv("OPENPAK_ROUTING_URL"); u != "" {
		s.routing = &routing.Client{BaseURL: u, Key: os.Getenv("OPENPAK_ROUTING_KEY")}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := s.routing.Refresh(ctx); err != nil {
				log.Printf("[playfab] routing table not fetched yet (home only until it is): %v", err)
			}
		}()
	}
	if *qosAddr != "" || *qosHost != "" {
		if *qosAddr == "" || *qosHost == "" {
			log.Fatal("[playfab] both PLAYFAB_QOS_ADDR and PLAYFAB_QOS_HOST are required")
		}
		_, port, err := net.SplitHostPort(*qosAddr)
		if err != nil || port != "3075" {
			log.Fatal("[playfab] Party QoS must listen on UDP port 3075")
		}
		s.qos, err = openPartyQos(*qosAddr, *qosHost)
		if err != nil {
			log.Fatalf("[playfab] QoS: %v", err)
		}
		defer s.qos.conn.Close()
	}
	if *partyAddr != "" || *partyHost != "" {
		if *partyAddr == "" || *partyHost == "" {
			log.Fatal("[playfab] both PLAYFAB_PARTY_ADDR and PLAYFAB_PARTY_HOST are required")
		}
		s.party, err = party.NewRelay(party.Config{
			ListenAddr:    *partyAddr,
			PublicHost:    *partyHost,
			CertDir:       *partyCertDir,
			TokenVerifier: s.verifyEntityForParty,
		})
		if err != nil {
			log.Fatalf("[playfab] Party relay: %v", err)
		}
		defer s.party.Close()
		log.Printf("[playfab] Party DTLS/XRNM relay bound on %s (public=%s port=%d thumb=%s...)", *partyAddr, *partyHost, s.party.Port(), s.party.Thumbprint()[:16])
	}
	api := &http.Server{Addr: *addr, Handler: httplog.Middleware(s), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		data := map[string]any{"status": "ok"}
		if s.qos != nil {
			data["qos_probes_served"] = s.qos.served.Load()
		}
		if s.party != nil {
			data["party_relay"] = s.party.Stats()
		}
		writeJSON(w, 200, data)
	})
	mux.HandleFunc("DELETE /internal/accounts/{id}/data", eraseHandler("playfab", state.erase))
	mux.HandleFunc("POST /internal/v1/entity/verify", s.internalVerifyEntityHandler(key))
	mux.HandleFunc("POST /internal/v1/platform-link", s.internalPlatformLinkHandler(key))
	h := &http.Server{Addr: *health, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	apiListener, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	healthListener, err := net.Listen("tcp", *health)
	if err != nil {
		apiListener.Close()
		log.Fatal(err)
	}
	errCh := make(chan error, 3)
	go func() { errCh <- api.Serve(apiListener) }()
	go func() { errCh <- h.Serve(healthListener) }()
	if s.qos != nil {
		go func() { errCh <- s.qos.serve() }()
		log.Printf("[playfab] Party QoS beacon bound on %s (%s)", *qosAddr, partyQosRegion)
	}
	log.Printf("[playfab] API on %s for %d title(s); health on %s", *addr, len(s.titles), *health)
	for _, cfg := range s.titles {
		log.Printf("[playfab] title=%s app=%s host=%s", cfg.Title, cfg.Application, cfg.Host)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	rw := emit.FromEnv("playfab")
	if rw.Enabled() {
		s.rw = rw
		defer func() {
			flushCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			rw.Close(flushCtx)
		}()
		if s.party != nil {
			s.startPartyRewardsWatcher(ctx, rw)
			log.Printf("[playfab] Party session rewards watcher enabled")
		}
	}
	select {
	case <-ctx.Done():
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("[playfab] listener stopped: %v", err)
		}
	}
	drain(6*time.Second, api, h)
}
