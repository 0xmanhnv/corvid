# Sessions

> Packages `agentcore`, `transcript` · `agentcore/agentcore.go`, `transcript/transcript.go`

A `Session` is one conversation. Each `Prompt` continues it. This page is about keeping it
beyond the process, and about talking to it while it works.

```go
session := agentcore.NewSession(opts)
defer session.Close() // stops background jobs
```

Use a session for one prompt at a time. Different sessions can run at once and can share a
provider.

| Method | Gives |
|---|---|
| `Messages()` | the conversation, all of it, also what was summarized |
| `Usage()`, `LastUsage()` | tokens of the session, tokens of the last prompt |
| `SessionID()` | the name of the session, made up if you did not set one |
| `Err()` | a configuration the session cannot run with |
| `Reset()` | an empty conversation and usage from zero. With a transcript, use a new session instead: the file is not reset, so a later resume brings the old messages back |

## Save and resume

```go
opts.Transcript = transcript.NewStore("sessions")
```

Now every message is appended to `sessions/<id>.jsonl` as it happens. In a new process,
make a session with the same options and load it:

```go
session := agentcore.NewSession(opts)
if err := session.Resume(id); err != nil {
	return err
}
```

`Resume` does not report an id it has never seen: the session is then simply empty. Check
`len(session.Messages())` if that matters. The next `Prompt` goes on where the conversation stopped, and new messages go to the same
file. The transcript holds the conversation, not the configuration: the prompt, tools and
rules come from the options you pass.

- **Summaries are kept.** A conversation that was [compacted](compaction.md) resumes in its
  short form.
- **A damaged line is skipped**, not fatal. This is usually the last one, cut off when the
  process died. `OnWarn` tells you.
- **Written is not flushed.** A line survives the death of the process. To survive a power
  cut, call `store.SetSync(true)`, which costs one disk sync for each append.
- **Files are plain text.** They hold everything the model and the tools said. Protect them
  accordingly.

Subagents have their own files, `sessions/<id>/subagents/agent-<agent id>.jsonl`.

## A tool call that was cut off

If the process died during a tool call, nobody knows whether it took effect. On resume the
model is told exactly that, and asked to check before it repeats anything. A tool can say
more about itself with `tool.Spec.Effect`:

| `Effect` | On resume, a call without a result |
|---|---|
| not set, or `tool.EffectRetrySafe` | may have run; check first |
| `tool.EffectKeyed` | if it had finished, its recorded result is used and it is not run again; if it had only started, the model is told to verify |
| `tool.EffectVerify` | the model is told to check whether it took effect |
| `tool.EffectAsk` | the model is told not to repeat it without confirmation |

Use `EffectKeyed` for a tool such as "send the payment". It needs a transcript: starts and
finishes are recorded in a file beside it. The texts are instructions to the model; if a
repeat would do real damage, let the receiving system reject a duplicate as well.

## Go back to an earlier point

`Store.Rewind` makes an earlier message the last one. Nothing is deleted from the file:

```go
recs, err := store.Load(store.MainPath(id))
if err != nil {
	return err
}
live := transcript.Live(recs) // the messages that count now
if err := store.Rewind(id, live[len(live)-3].UUID); err != nil {
	return err
}
```

Do this while no session is writing to the file, then `Resume`. Choose a point where no
tool call is left without its result.

## Talk to a run in progress

These three are safe to call from another goroutine while `Prompt` runs:

```go
session.Enqueue("The staging server is down, use the test server.", "")
session.FollowUp("When you are done, update the changelog.", "")
session.StopAfter()
```

| Call | Takes effect |
|---|---|
| `Enqueue` | after the current step: the model reads it with the next request |
| `FollowUp` | when the model would otherwise stop |
| `StopAfter` | after the current step the run ends, with the reason `stop_after` and no error |

The second argument is a key against repeats: a message with a key that was already used
is dropped, and the call returns false. Use `""` if you do not need it.

Call `StopAfter` only while a run is in progress. A request made between two prompts is
kept, and ends the next run after its first step.

To stop at once, cancel the context instead. Calls that were interrupted get a result that
says so, and you can prompt the session again.
