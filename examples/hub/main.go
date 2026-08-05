package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ClownSketch/mailkit"
)

// main 动态托管一个邮箱账号，并在进程关闭时停止会话。
func main() {
	provider, err := mailkit.BuiltinProvider(mailkit.ProviderQQ)
	if err != nil {
		log.Fatal(err)
	}
	hub, err := mailkit.NewHub(mailkit.HubConfig{
		CursorStore: mailkit.NewMemoryCursorStore(),
		Handler: mailkit.MessageHandlerFunc(func(_ context.Context, message mailkit.ReceivedMessage) mailkit.ProcessResult {
			log.Printf("account=%s uid=%d subject=%q", message.AccountID, message.UID, message.Subject)
			return mailkit.CommitMessage()
		}),
	})
	if err != nil {
		log.Fatal(err)
	}
	config := mailkit.NewAccountConfig(
		"example-qq",
		provider,
		mailkit.PasswordAuth(os.Getenv("MAIL_USERNAME"), os.Getenv("MAIL_PASSWORD")),
	)
	config.Query.Fetch.IncludeBody = true
	if err := hub.Register(config); err != nil {
		log.Fatal(err)
	}
	if err := hub.Online(context.Background(), config.ID); err != nil {
		log.Fatal(err)
	}
	stopCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-stopCtx.Done()
	closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := hub.Close(closeCtx); err != nil {
		log.Printf("close hub: %v", err)
	}
}
