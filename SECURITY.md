# Security Policy

## Reporting a Vulnerability

Please report suspected vulnerabilities privately through GitHub Security Advisories for this repository. Do not include live mailbox credentials, access tokens, message bodies, or production server addresses in a public issue.

## Credential Boundary

MailKit accepts credentials in memory to establish SMTP and IMAP sessions. It does not persist, encrypt, rotate, or log credentials. Applications are responsible for encrypted storage, access control, OAuth2 refresh-token handling, and credential rotation.

`Auth` implements redacted string formatting so routine `%v`, `%+v`, and `%#v` logging does not expose passwords or token-source internals. Applications must still avoid logging raw configuration sources, environment variables, or values returned by `TokenSource`.

Plaintext authentication is disabled unless `AllowInsecureAuth` is explicitly enabled. Production deployments should use STARTTLS or implicit TLS.

## Input Boundary

MailKit validates outbound address and header fields, rejects CRLF/control-character injection in message and attachment metadata, and limits inbound MIME and attachment reads. Applications remain responsible for validating the business meaning of email content and for preventing untrusted attachment data from reaching unsafe file paths or command execution.

Configuration values, `OutgoingMessage` values, custom dialers, token sources, and attachment sources must not be mutated unsafely while MailKit is using them. MailKit clones supported mutable configuration fields, but it cannot synchronize state owned by the calling application.
