# Send through SMTP submission

Create a key of kind `smtp`. Log in with username `concord_smtp_<keyid12>` and, as the password, the 52-character secret. Use port 587 with STARTTLS or 465 with implicit TLS; plaintext AUTH is refused. See [docs/SMTP.md](../../docs/SMTP.md) for reply codes.

## swaks

```sh
swaks --server smtp.concord.example:587 --tls \
  --auth LOGIN --auth-user "concord_smtp_<keyid12>" --auth-password "<secret52>" \
  --from hi@acme.com --to delivered@sandbox.concord.dev \
  --h-Subject "Hello from Concord" --body "It works."
```

## Go `net/smtp`

```go
package main

import (
	"fmt"
	"log"
	"net/smtp"
	"os"
)

func main() {
	user := os.Getenv("CONCORD_SMTP_USER") // concord_smtp_<keyid12>
	pass := os.Getenv("CONCORD_SMTP_PASS") // the 52-character secret
	addr := "smtp.concord.example:587"

	msg := []byte("From: hi@acme.com\r\n" +
		"To: delivered@sandbox.concord.dev\r\n" +
		"Subject: Hello from Concord\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" +
		"It works.\r\n")

	// smtp.SendMail upgrades with STARTTLS when the server offers it and
	// verifies the certificate against the host name in addr.
	auth := smtp.PlainAuth("", user, pass, "smtp.concord.example")
	if err := smtp.SendMail(addr, auth, "hi@acme.com", []string{"delivered@sandbox.concord.dev"}, msg); err != nil {
		log.Fatal(err)
	}
	fmt.Println("accepted")
}
```

A `250` reply means the message passed every policy gate and is queued. `4xx` is temporary (retry later); `5xx` is permanent (fix the message). Failures carry the same `reason` codes as the REST API in the reply text.
