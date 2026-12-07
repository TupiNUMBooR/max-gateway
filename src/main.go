// main.go
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/tupinumboor/go-logger"
)

var version = "dev"

func retentionSetting(name string, fallback, minimum time.Duration) (time.Duration, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration < minimum {
		return 0, fmt.Errorf("%s must be a duration of at least %s", name, minimum)
	}
	return duration, nil
}

func downloadLimitSetting() (int64, error) {
	value := os.Getenv("MAX_DOWNLOAD_FILE_MIB")
	if value == "" {
		return defaultDownloadFileLimit, nil
	}
	mib, err := strconv.ParseInt(value, 10, 64)
	const maxMiB = (maxBody - maxJSON) >> 20
	if err != nil || mib < 1 || mib > maxMiB {
		return 0, fmt.Errorf("MAX_DOWNLOAD_FILE_MIB must be an integer between 1 and %d", maxMiB)
	}
	return mib << 20, nil
}

func run() error {
	downloadLimit, err := downloadLimitSetting()
	if err != nil {
		return err
	}
	callbackRetention, err := retentionSetting("CALLBACK_RETENTION", defaultCallbackRetention, time.Second)
	if err != nil {
		return err
	}
	sendRetention, err := retentionSetting("SEND_RETENTION", defaultSendRetention, defaultSendRetention)
	if err != nil {
		return err
	}
	token := os.Getenv("MAX_BOT_TOKEN")
	id := os.Getenv("GATEWAY_ID")
	callback := os.Getenv("MESSENGER_CALLBACK_URL")
	if token == "" || id == "" || callback == "" {
		return errors.New("MAX_BOT_TOKEN, GATEWAY_ID and MESSENGER_CALLBACK_URL are required")
	}
	base := os.Getenv("MAX_API_URL")
	if base == "" {
		base = "https://platform-api2.max.ru"
	}
	for _, value := range []string{base, callback} {
		u, err := url.Parse(value)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
			return errors.New("MAX_API_URL and MESSENGER_CALLBACK_URL must be HTTP(S) URLs")
		}
	}
	store, err := openStore("/data/max-gateway.sqlite")
	if err != nil {
		return err
	}
	defer store.Close()
	store.callbackRetention = callbackRetention
	store.sendRetention = sendRetention
	client := &http.Client{Timeout: 55 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	s := &service{
		store: store, max: maxClient{base: strings.TrimRight(base, "/"), token: token, http: client},
		gatewayID: id, callback: callback, downloadFileLimit: downloadLimit, wake: make(chan struct{}, 1),
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	logger.Info("Starting max-gateway (version=%s)", version)
	listener, err := net.Listen("tcp", ":8080")
	if err != nil {
		return err
	}
	defer listener.Close()
	workers := make(chan struct{}, 2)
	go func() { s.poll(ctx); workers <- struct{}{} }()
	go func() { s.deliver(ctx); workers <- struct{}{} }()
	server := &http.Server{Addr: ":8080", Handler: s.routes(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 2 * time.Minute, IdleTimeout: 60 * time.Second}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	logger.Info("Listening inside container on :8080")
	select {
	case err = <-done:
	case <-ctx.Done():
	}
	logger.Info("Shutting down max-gateway (version=%s)", version)
	cancel()
	shutdown, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	if e := server.Shutdown(shutdown); e != nil {
		_ = server.Close()
		if err == nil {
			err = e
		}
	}
	<-workers
	<-workers
	logger.Info("Stopped max-gateway (version=%s)", version)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func main() {
	if err := run(); err != nil {
		logger.Error("%s", fmt.Sprint(err))
		os.Exit(1)
	}
}
