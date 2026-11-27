// Command odraz-gateway is the Odraz web gateway: it signs users in to their storage servers, keeps their tokens
// server side and exposes the files API (see docs/api.md) to a web UI. It has no way to sign in without a real
// credential: the demo's one-click login lives in cmd/demo-gateway.
//
//	odraz-gateway -public-url https://files.example.com \
//	    -backend 'id=cloud,vendor=opencloud,url=https://cloud.example.com' \
//	    -backend 'id=nc,vendor=nextcloud,url=https://nc.example.com'
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/odrazdotxyz/odraz-gateway/examples/vanilla"
	"github.com/odrazdotxyz/odraz-gateway/pkg/gateway"
)

// backends collects repeated -backend flags.
type backends []gateway.Backend

func (b *backends) String() string { return fmt.Sprint(len(*b)) }
func (b *backends) Set(v string) error {
	be, err := parseBackend(v)
	if err != nil {
		return err
	}
	*b = append(*b, be)
	return nil
}

// parseBackend reads "id=cloud,vendor=opencloud,url=https://host,insecure=true". Only vendor and url are required;
// id defaults to the vendor. insecure accepts that one server's self-signed certificate.
func parseBackend(v string) (gateway.Backend, error) {
	var be gateway.Backend
	for _, kv := range strings.Split(v, ",") {
		k, val, ok := strings.Cut(strings.TrimSpace(kv), "=")
		if !ok {
			return be, fmt.Errorf("backend %q: %q is not key=value", v, kv)
		}
		switch k {
		case "id":
			be.ID = val
		case "vendor":
			be.Vendor = val
		case "url":
			be.URL = strings.TrimRight(val, "/")
		case "canonical-url":
			if !strings.HasPrefix(val, "http://") && !strings.HasPrefix(val, "https://") {
				return be, fmt.Errorf("backend %q: canonical-url must start with http:// or https://", v)
			}
			be.CanonicalURL = strings.TrimRight(val, "/")
		case "insecure":
			b, err := strconv.ParseBool(val)
			if err != nil {
				return be, fmt.Errorf("backend %q: insecure must be true or false", v)
			}
			be.Insecure = b
		default:
			return be, fmt.Errorf("backend %q: unknown key %q (use id, vendor, url, canonical-url, insecure)", v, k)
		}
	}
	if be.Vendor != "opencloud" && be.Vendor != "nextcloud" {
		return be, fmt.Errorf("backend %q: vendor must be opencloud or nextcloud", v)
	}
	if !strings.HasPrefix(be.URL, "http://") && !strings.HasPrefix(be.URL, "https://") {
		return be, fmt.Errorf("backend %q: url must start with http:// or https://", v)
	}
	if be.ID == "" {
		be.ID = be.Vendor
	}
	if strings.HasPrefix(be.ID, "@") {
		return be, fmt.Errorf("backend %q: an id may not start with @", v)
	}
	return be, nil
}

func env(k string) string { return os.Getenv("ODRAZ_" + k) }

func envBool(k string) bool { b, _ := strconv.ParseBool(env(k)); return b }

func main() {
	cfg := gateway.Config{WebFS: vanilla.FS()}
	var bs backends
	flag.Var(&bs, "backend", "a storage server: id=NAME,vendor=opencloud|nextcloud,url=URL[,canonical-url=URL][,insecure=true]; repeat for several (env ODRAZ_BACKENDS, separated by semicolons)")
	flag.StringVar(&cfg.Listen, "listen", orDefault(env("LISTEN"), "127.0.0.1:8080"), "address to listen on; env ODRAZ_LISTEN")
	flag.StringVar(&cfg.PublicURL, "public-url", orDefault(env("PUBLIC_URL"), "http://localhost:8080"), "URL browsers use to reach the gateway (https in production: cookies are then Secure; also the OIDC callback base); env ODRAZ_PUBLIC_URL")
	flag.StringVar(&cfg.ClientID, "client-id", orDefault(env("CLIENT_ID"), "odraz-gateway"), "OIDC client ID registered for the gateway in the identity provider; env ODRAZ_CLIENT_ID")
	flag.StringVar(&cfg.WebDir, "web-dir", env("WEB_DIR"), "serve the web UI from this folder (for example the UI's dist/) instead of the one built in; env ODRAZ_WEB_DIR")
	flag.BoolVar(&cfg.TrustProxy, "trust-proxy", envBool("TRUST_PROXY"), "behind a reverse proxy: use X-Forwarded-For for the client address; env ODRAZ_TRUST_PROXY")
	flag.BoolVar(&cfg.ReadOnly, "read-only", envBool("READ_ONLY"), "refuse every change (upload, rename, move, copy, delete, settings) and open documents in view mode; env ODRAZ_READ_ONLY")
	flag.Int64Var(&cfg.Limits.MaxUploadBytes, "max-upload-bytes", 0, "largest upload in bytes (default 5 GiB)")
	flag.IntVar(&cfg.Limits.AuthPerMinute, "auth-rate", 0, "sign-in attempts per minute per client address (default 20, -1 off)")
	flag.IntVar(&cfg.Limits.APIPerMinute, "api-rate", 0, "API calls per minute per client address (default 6000, -1 off)")
	sessionFile := flag.String("session-file", env("SESSION_FILE"), "keep sessions and tokens in this encrypted file so they survive a restart (needs ODRAZ_SESSION_KEY); env ODRAZ_SESSION_FILE")
	flag.StringVar(&cfg.Office.URL, "office-url", env("OFFICE_URL"), "document editor server for everyone (env ODRAZ_OFFICE_URL); empty: users may set their own")
	flag.StringVar(&cfg.Office.Secret, "office-secret", env("OFFICE_SECRET"), "the editor's JWT secret; prefer the env ODRAZ_OFFICE_SECRET (a flag shows in the process list)")
	flag.BoolVar(&cfg.Office.AllowPrivate, "office-allow-private", envBool("OFFICE_ALLOW_PRIVATE"), "let users' own editor URLs point at private addresses (Docker); env ODRAZ_OFFICE_ALLOW_PRIVATE")
	flag.StringVar(&cfg.Office.GatewayURL, "office-gateway-url", env("OFFICE_GATEWAY_URL"), "where the editor reaches this gateway if not the public URL; env ODRAZ_OFFICE_GATEWAY_URL")
	flag.StringVar(&cfg.Office.Listen, "office-listen", env("OFFICE_LISTEN"), "serve only the editor's callback routes on this extra address; env ODRAZ_OFFICE_LISTEN")
	flag.BoolVar(&cfg.Archive.AllowPrivate, "archive-allow-private", envBool("ARCHIVE_ALLOW_PRIVATE"), "let users' S3 archive targets be at private addresses, over http too (a MinIO on your network); env ODRAZ_ARCHIVE_ALLOW_PRIVATE")
	workers, _ := strconv.Atoi(env("ARCHIVE_WORKERS"))
	flag.IntVar(&cfg.Archive.Workers, "archive-workers", workers, "items archived or restored at once, for everyone (default 2; about 250 MiB of memory each); env ODRAZ_ARCHIVE_WORKERS")
	healthcheck := flag.Bool("healthcheck", false, "probe a running gateway at -listen (for the container's HEALTHCHECK, which has no curl) and exit 0 if it is healthy")
	flag.Parse()
	if *healthcheck {
		os.Exit(probe(cfg.Listen))
	}

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	cfg.Logger = log
	cfg.Backends = bs
	if len(cfg.Backends) == 0 && env("BACKENDS") != "" {
		for _, v := range strings.Split(env("BACKENDS"), ";") {
			be, err := parseBackend(v)
			if err != nil {
				fatal(log, err)
			}
			cfg.Backends = append(cfg.Backends, be)
		}
	}
	if len(cfg.Backends) == 0 {
		fatal(log, fmt.Errorf("no backend: give at least one -backend (or ODRAZ_BACKENDS)"))
	}
	seen := map[string]bool{}
	for _, b := range cfg.Backends {
		if seen[b.ID] {
			fatal(log, fmt.Errorf("two backends have the id %q", b.ID))
		}
		seen[b.ID] = true
		log.Info("backend", "id", b.ID, "vendor", b.Vendor, "url", b.URL, "insecure", b.Insecure)
	}
	if cfg.Office.URL != "" && cfg.Office.Secret == "" {
		fatal(log, fmt.Errorf("-office-url needs the editor's secret: set ODRAZ_OFFICE_SECRET"))
	}

	switch {
	case *sessionFile != "":
		k, err := gateway.ParseKey(env("SESSION_KEY"))
		if err != nil {
			fatal(log, fmt.Errorf("-session-file needs ODRAZ_SESSION_KEY: %w", err))
		}
		if cfg.Store, err = gateway.NewFileStore(*sessionFile, k); err != nil {
			fatal(log, err)
		}
		log.Info("sessions are kept in an encrypted file", "file", *sessionFile)
	default:
		log.Warn("sessions are kept in memory only: every restart signs everyone out and forgets their editor settings (set -session-file and ODRAZ_SESSION_KEY)")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := gateway.New(cfg).Run(ctx); err != nil {
		fatal(log, err)
	}
}

// probe asks a running gateway on addr whether it is alive: exit code 0 if so.
func probe(addr string) int {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 1
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	c := http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://" + net.JoinHostPort(host, port) + "/healthz")
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

func orDefault(v, d string) string {
	if v != "" {
		return v
	}
	return d
}

func fatal(log *slog.Logger, err error) {
	log.Error("stopping", "error", err.Error())
	os.Exit(1)
}
