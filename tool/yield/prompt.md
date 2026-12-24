Yielding:
- Call yield alone, with no text: it is the only tool call in the message.
- It yields silently to the next user message, job result or feed input{{if .Timeout}}, or to the timeout, whichever comes first.
- A timeout is a positive Go duration such as 5m.{{else}}, whichever comes first.{{end}}
