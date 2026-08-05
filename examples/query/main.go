package main

import (
	"context"
	"log"
	"os"
	"time"

	"github.com/ClownSketch/mailkit"
)

// main 查询网易 163 邮箱中指定主题的新邮件。
func main() {
	provider, err := mailkit.BuiltinProvider(mailkit.ProviderNetEase163)
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	mailbox, err := mailkit.OpenMailbox(ctx, mailkit.MailboxConfig{
		AccountID: "example-163",
		Endpoint:  provider.IMAP,
		Auth:      mailkit.PasswordAuth(os.Getenv("MAIL_USERNAME"), os.Getenv("MAIL_PASSWORD")),
	})
	if err != nil {
		log.Fatal(err)
	}
	defer mailbox.Close(context.Background())
	result, err := mailbox.Search(ctx, mailkit.SearchQuery{
		Mailbox: "INBOX",
		Subject: os.Getenv("MAIL_SUBJECT"),
		Limit:   20,
		Fetch: mailkit.FetchOptions{
			IncludeBody: true,
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	for _, message := range result.Messages {
		log.Printf("uid=%d subject=%q parse_error=%v", message.UID, message.Subject, message.ParseError)
	}
}
