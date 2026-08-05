package mailkit

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	message "github.com/emersion/go-message"
	messageMail "github.com/emersion/go-message/mail"
)

// normalized 返回补齐正文读取上限后的配置副本。
func (o FetchOptions) normalized() FetchOptions {
	result := o
	if result.MaxMessageBytes == 0 {
		result.MaxMessageBytes = defaultMaxMessageBytes
	}
	if result.MaxAttachmentBytes == 0 {
		result.MaxAttachmentBytes = defaultMaxAttachmentBytes
	}
	return result
}

// parseMIMEMessage 解析邮件头、正文和附件，并把单封邮件错误留在消息上。
func parseMIMEMessage(target *ReceivedMessage, source io.Reader, options FetchOptions) {
	options = options.normalized()
	messageReadLimit := options.MaxMessageBytes + 1
	if options.MaxMessageBytes == math.MaxInt64 {
		messageReadLimit = math.MaxInt64
	}
	limitedSource := &io.LimitedReader{R: source, N: messageReadLimit}
	reader, createErr := messageMail.CreateReader(limitedSource)
	if reader == nil {
		target.ParseError = createErr
		return
	}
	defer func() {
		target.ParseError = errors.Join(target.ParseError, reader.Close())
		if limitedSource.N == 0 {
			target.ParseError = errors.Join(
				target.ParseError,
				fmt.Errorf("%w: MIME stream exceeds %d bytes", ErrMessageTooLarge, options.MaxMessageBytes),
			)
		}
	}()
	if createErr != nil && !message.IsUnknownCharset(createErr) {
		target.ParseError = createErr
		return
	}
	target.ParseError = createErr
	target.Headers = readMessageHeaders(reader.Header)
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if part == nil {
			target.ParseError = errors.Join(target.ParseError, err)
			break
		}
		if err != nil && !message.IsUnknownCharset(err) {
			target.ParseError = errors.Join(target.ParseError, err)
			break
		}
		target.ParseError = errors.Join(target.ParseError, err)
		switch header := part.Header.(type) {
		case *messageMail.InlineHeader:
			parseInlinePart(target, header, part.Body, options)
		case *messageMail.AttachmentHeader:
			parseAttachmentPart(target, header, part.Body, options)
		default:
			_, _ = io.Copy(io.Discard, part.Body)
		}
	}
}

// parseInlinePart 解析文本正文或内嵌资源。
func parseInlinePart(
	target *ReceivedMessage,
	header *messageMail.InlineHeader,
	body io.Reader,
	options FetchOptions,
) {
	contentType, _, err := header.ContentType()
	if err != nil {
		target.ParseError = errors.Join(target.ParseError, err)
	}
	switch strings.ToLower(contentType) {
	case "text/plain":
		content, readErr := io.ReadAll(body)
		target.ParseError = errors.Join(target.ParseError, readErr)
		if target.Text == "" {
			target.Text = string(content)
		}
	case "text/html":
		content, readErr := io.ReadAll(body)
		target.ParseError = errors.Join(target.ParseError, readErr)
		if target.HTML == "" {
			target.HTML = string(content)
		}
	default:
		parseInlineAttachment(target, header, body, options)
	}
}

// parseInlineAttachment 将非文本 inline part 转换为标准附件。
func parseInlineAttachment(
	target *ReceivedMessage,
	header *messageMail.InlineHeader,
	body io.Reader,
	options FetchOptions,
) {
	contentType, typeParams, _ := header.ContentType()
	_, dispositionParams, _ := header.ContentDisposition()
	filename := dispositionParams["filename"]
	if filename == "" {
		filename = typeParams["name"]
	}
	appendReceivedAttachment(target, ReceivedAttachment{
		Filename:    filename,
		ContentType: contentType,
		ContentID:   strings.Trim(header.Get("Content-Id"), "<>"),
		Inline:      true,
	}, body, options)
}

// parseAttachmentPart 解析普通附件。
func parseAttachmentPart(
	target *ReceivedMessage,
	header *messageMail.AttachmentHeader,
	body io.Reader,
	options FetchOptions,
) {
	filename, nameErr := header.Filename()
	contentType, _, typeErr := header.ContentType()
	target.ParseError = errors.Join(target.ParseError, nameErr, typeErr)
	appendReceivedAttachment(target, ReceivedAttachment{
		Filename:    filename,
		ContentType: contentType,
		ContentID:   strings.Trim(header.Get("Content-Id"), "<>"),
	}, body, options)
}

// appendReceivedAttachment 读取附件，并在超过上限时仅保留元数据和实际大小。
func appendReceivedAttachment(
	target *ReceivedMessage,
	attachment ReceivedAttachment,
	body io.Reader,
	options FetchOptions,
) {
	if !options.IncludeAttachments {
		size, err := io.Copy(io.Discard, body)
		attachment.Size = size
		target.ParseError = errors.Join(target.ParseError, err)
		target.Attachments = append(target.Attachments, attachment)
		return
	}
	capacity := min(int64(32<<10), options.MaxAttachmentBytes)
	buffer := bytes.NewBuffer(make([]byte, 0, int(capacity)))
	attachmentReadLimit := options.MaxAttachmentBytes + 1
	if options.MaxAttachmentBytes == math.MaxInt64 {
		attachmentReadLimit = math.MaxInt64
	}
	written, err := io.CopyN(buffer, body, attachmentReadLimit)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	attachment.Size = written
	if written <= options.MaxAttachmentBytes {
		attachment.Data = append([]byte(nil), buffer.Bytes()...)
	} else {
		remaining, copyErr := io.Copy(io.Discard, body)
		attachment.Size += remaining
		err = errors.Join(
			err,
			copyErr,
			fmt.Errorf("%w: attachment %q exceeds %d bytes", ErrMessageTooLarge, attachment.Filename, options.MaxAttachmentBytes),
		)
	}
	target.ParseError = errors.Join(target.ParseError, err)
	target.Attachments = append(target.Attachments, attachment)
}

// readMessageHeaders 把 MIME 邮件头复制为普通映射。
func readMessageHeaders(header messageMail.Header) map[string][]string {
	fields := header.Fields()
	result := make(map[string][]string, fields.Len())
	for fields.Next() {
		value, err := fields.Text()
		if err != nil {
			value = fields.Value()
		}
		result[fields.Key()] = append(result[fields.Key()], value)
	}
	return result
}
