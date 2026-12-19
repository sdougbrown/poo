Feeds:
- Use feeds (action: "list") to see feed instances and their IDs.
- Use feeds (action: "inspect", id: "feed:inbox") for details or feeds (action: "cancel", id: "feed:inbox") to stop that instance.
- The jobs tool also lists, inspects and cancels feeds. Pass the feed ID as `job` there.
{{if or .OptionalFeeds .AdHoc}}
Checking in on a job:
- If the timer feed is available, subscribe with once and until_job. For example, {"action": "subscribe", "feed": "timer", "scope": {"schedule": "10m"}, "once": true, "until_job": "j3"} wakes you once in 10 minutes, unless j3 ends first.
- If j3 ends first, the timer stops by itself and j3's own result is your wake. Do not cancel it.
- Pick each wait from what the last check showed, such as progress counts or an estimated finish.
- A timer wake carries no output. On each wake, check the job's progress, such as the tail of its log. Then set another timer to check in again, end your turn to wait for the job to complete, or cancel the job.
- A feed that reports events works the same way with "once": true. Its first event wakes you, then the instance stops.

Feeds you can start:
- Use feeds (action: "subscribe") to start a source below. Use feeds (action: "list") to see the available sources.
- Subscribing the same feed, scope and end condition again reaches the instance that is already there.
- A call sets "once": true to stop the instance after its first input, or "until_job" to stop it when that job ends.
- The end condition belongs to the instance: the same feed and scope under another condition is another instance.
- A session runs at most {{.MaxInstances}} feed instances at once. At the limit, stop one with feeds (action: "cancel") first.
- A feed whose filter failed is suspended, and subscribing to it again starts it again.
- A scope says what to watch. Each field takes one string. Where the feed gives a pattern, the whole value must match it.
- A prompt is the question the decision model is asked about each message, and it replaces the feed's own question while it is set. An empty prompt clears it.
- With a nonempty prompt, list the top-level data keys the decision model needs. An omitted or empty list sends no data.
- A feed whose manifest runs a filter command takes no prompt, and neither does a session with no decision model.
{{if .AdHoc}}- The subscribe action also takes a `command` or `saved` Bash source instead of `feed`, plus optional `args` and `input`. Write one JSON record per stdout line. Ad-hoc feeds never restart or resume. They require Bash permission and share the session's delivery and unattended wake budgets. Use a background job instead when only the exit result matters.
{{end}}{{range .OptionalFeeds}}- {{.Name}}{{with .Description}}: {{.}}{{end}}
{{with .Scope}}  The subscription supplies the scope field{{if gt (len .) 1}}s{{end}} {{range $i, $field := .}}{{if $i}}, {{end}}{{$field.Name}}{{with .Description}}: {{.}}{{end}}{{with .Pattern}} (must match {{.}}){{end}}{{end}}.
{{end}}{{end}}{{end}}
