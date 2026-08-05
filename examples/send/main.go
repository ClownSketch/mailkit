package main

import (
	"context"
	"log"
	"os"
	"time"

	"github.com/ClownSketch/mailkit"
)

// main 使用 QQ 邮箱应用专用密码发送一封普通邮件。
func main() {
	provider, err := mailkit.BuiltinProvider(mailkit.ProviderQQ)
	if err != nil {
		log.Fatal(err)
	}
	sender, err := mailkit.NewSender(mailkit.SenderConfig{
		Endpoint: provider.SMTP,
		Auth:     mailkit.PasswordAuth(os.Getenv("MAIL_USERNAME"), os.Getenv("MAIL_PASSWORD")),
	})
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer closeCancel()
		_ = sender.Close(closeCtx)
	}()
	message := mailkit.OutgoingMessage{
		From:    mailkit.Address{Name: "MailKit", Email: os.Getenv("MAIL_USERNAME")},
		To:      []mailkit.Address{{Email: os.Getenv("MAIL_TO")}},
		Subject: "MailKit example",
		Text:    "MailKit plain text body.",
		HTML:    "<p>MailKit HTML body.</p>",
	}
	if err := sender.Send(context.Background(), message); err != nil {
		log.Fatal(err)
	}
}
