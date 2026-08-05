# Changelog

All notable changes to this project will be documented in this file.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project uses [Semantic Versioning](https://semver.org/).

## [1.0.0] - 2026-08-05

### Added

- SMTP Sender with bounded connection reuse, ordered batch results and controlled temporary-error retry.
- IMAP Mailbox with stable search models, MIME parsing and message-size limits.
- Dynamic multi-account Hub with online, offline, update, remove, reconnect and graceful shutdown.
- Password/application-password and XOAUTH2 authentication.
- Gmail, Microsoft, QQ, Tencent Exmail, NetEase 163 and NetEase 126 provider profiles.
- Pluggable monotonic CursorStore and an in-memory implementation.
- Shared SMTP/IMAP `DialContext` for application-managed proxies and custom network routes.
- TLS 1.2 defaults, endpoint host verification and explicit plaintext-authentication opt-in.
- Bounded MIME stream and attachment parsing to protect long-running mailbox workers.
- Resumable graceful shutdown for Sender, Mailbox and Hub.
- Local SMTP/IMAP protocol integration tests, race tests and concurrency benchmarks.
- Explicit first-online history policy; new accounts listen after the latest UID by default and can opt into history replay.
- One-pass UID backlog scanning with exact batched fetches to avoid repeated full mailbox searches.
- SMTP STARTTLS, IMAP STARTTLS/implicit TLS, XOAUTH2 and Hub protocol integration coverage.
- Attachment metadata validation, nil-reader protection and malformed MIME fuzz coverage.
- Redacted `Auth` formatting to prevent accidental password disclosure in configuration logs.

### Fixed

- Treat network disconnects during IMAP authentication as temporary connection errors instead of permanent credential failures.
- Return an empty result for `AfterUID=math.MaxUint32` instead of accidentally searching the whole mailbox.
