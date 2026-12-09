package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/syenalabs/podploy/internal/config"
	"github.com/syenalabs/podploy/internal/deploy"
	"github.com/syenalabs/podploy/internal/httpui"
	"github.com/syenalabs/podploy/internal/notify"
	"github.com/syenalabs/podploy/internal/podman"
	"github.com/syenalabs/podploy/internal/security"
	"github.com/syenalabs/podploy/internal/store"
)

const version = "0.2.0"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "--version", "-v":
			fmt.Println("podploy", version)
			return
		case "doctor":
			doctor()
			return
		case "help", "--help", "-h":
			usage()
			return
		case "serve":
			os.Args = os.Args[1:]
		}
	}
	fs := flag.NewFlagSet("podploy", flag.ExitOnError)
	listen := fs.String("listen", "", "override listen address")
	_ = fs.Parse(os.Args[1:])
	cfg, err := config.Load()
	if err != nil {
		log.Fatal(err)
	}
	if *listen != "" {
		cfg.ListenAddr = *listen
	}
	if err = cfg.Validate(); err != nil {
		log.Fatal(err)
	}
	if err = httpui.EnsureDataDirs(cfg); err != nil {
		log.Fatal(err)
	}
	key, err := security.LoadOrCreateKey(filepath.Join(cfg.ConfigDir, "master.key"))
	if err != nil {
		log.Fatal(err)
	}
	db, err := store.Open(filepath.Join(cfg.DataDir, "podploy.db"))
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	if err = store.Migrate(db); err != nil {
		log.Fatal(err)
	}
	if err = httpui.BootstrapAdmin(db, cfg); err != nil {
		log.Fatal(err)
	}
	pc := podman.Client{Binary: cfg.PodmanBinary}
	checkCtx, checkCancel := context.WithTimeout(context.Background(), 8*time.Second)
	if err = pc.CheckRootless(checkCtx); err != nil {
		log.Printf("WARNING: rootless Podman check failed: %v", err)
	} else {
		log.Printf("Rootless Podman available")
	}
	checkCancel()
	linger, err := execCommand("loginctl", "show-user", os.Getenv("USER"), "-p", "Linger")
	if err == nil && linger != "Linger=yes" {
		log.Printf("WARNING: user lingering is disabled; run: sudo loginctl enable-linger %s", os.Getenv("USER"))
	}
	worker := deploy.NewWorker(db, cfg, pc, key)
	worker.Notify = func(message string) {
		get := func(k string) string {
			rr, er := db.Query(`SELECT value_enc FROM settings WHERE key=?`, k)
			if er != nil || len(rr) == 0 {
				return ""
			}
			v, _ := security.Decrypt(key, fmt.Sprint(rr[0]["value_enc"]))
			return v
		}
		token, chat := get("telegram_bot_token"), get("telegram_chat_id")
		if token != "" && chat != "" {
			ctx, c := context.WithTimeout(context.Background(), 12*time.Second)
			if e := (notify.Telegram{Token: token, ChatID: chat}).Send(ctx, message); e != nil {
				log.Printf("Telegram notification failed: %v", e)
			}
			c()
		}
		if hook := get("notify_webhook_url"); hook != "" {
			ctx, c := context.WithTimeout(context.Background(), 12*time.Second)
			if e := (notify.Webhook{URL: hook}).Send(ctx, message); e != nil {
				log.Printf("Chat webhook notification failed: %v", e)
			}
			c()
		}
		host := get("smtp_host")
		if host != "" {
			port, _ := strconv.Atoi(get("smtp_port"))
			mail := notify.Email{Host: host, Port: port, Username: get("smtp_username"), Password: get("smtp_password"), From: get("smtp_from"), To: get("smtp_to")}
			if mail.To != "" {
				if e := mail.Send("Podploy deployment notification", message); e != nil {
					log.Printf("Email notification failed: %v", e)
				}
			}
		}
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	worker.Start(ctx)
	worker.ResumeQueued()
	srv := httpui.New(cfg, db, key, pc, worker)
	httpServer := &http.Server{Addr: cfg.ListenAddr, Handler: srv.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 20 * time.Second, WriteTimeout: 120 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 20}
	go func() {
		<-ctx.Done()
		shutdown, c := context.WithTimeout(context.Background(), 15*time.Second)
		defer c()
		_ = httpServer.Shutdown(shutdown)
	}()
	log.Printf("Podploy %s listening on %s (rootless Podman control plane)", version, cfg.ListenAddr)
	if err = httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
func doctor() {
	cfg, err := config.Load()
	if err != nil {
		fmt.Println("config:", err)
		os.Exit(1)
	}
	fmt.Println("Podploy", version)
	fmt.Println("Config directory:", cfg.ConfigDir)
	fmt.Println("Data directory:", cfg.DataDir)
	fmt.Println("Listen address:", cfg.ListenAddr)
	for _, name := range []string{"podman", "git", "systemctl", "loginctl", "gcc"} {
		p, e := execLookPath(name)
		if e != nil {
			fmt.Printf("%-12s MISSING\n", name)
		} else {
			fmt.Printf("%-12s %s\n", name, p)
		}
	}
	pc := podman.Client{Binary: cfg.PodmanBinary}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if e := pc.CheckRootless(ctx); e != nil {
		fmt.Println("Rootless Podman: NOT READY -", e)
	} else {
		fmt.Println("Rootless Podman: OK")
	}
	if _, e := os.Stat("/usr/include/sqlite3.h"); e != nil {
		fmt.Println("SQLite development header: MISSING (install libsqlite3-dev)")
	} else {
		fmt.Println("SQLite development header: OK")
	}
}
func usage() {
	fmt.Print("Podploy - self-hosted Podman deployment control plane\n\nUsage:\n  podploy serve [--listen 127.0.0.1:8100]\n  podploy doctor\n  podploy version\n")
}
func execCommand(name string, args ...string) (string, error) { return runCommand(name, args...) }
func runCommand(name string, args ...string) (string, error) {
	p, err := exec.LookPath(name)
	if err != nil {
		return "", err
	}
	out, err := exec.Command(p, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}
func execLookPath(name string) (string, error) { return exec.LookPath(name) }
