> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Streaming a run's output

- `GET /api/v1/runs/{id}/output/stream` sends a run's stdout as it is written, one event per line, and ends when the run's capture is final.
- Whoever may read `GET /runs/{id}/output` may follow it, and the stream stops the moment that stops being true.
- Any replica serves it, and a cursor resumes it on any other.
- To show progress from an orchestrator or a script, follow this route instead of polling `GET /runs/{id}/output`.

## What it carries

The stream carries the masked stdout of a run that keeps its output, the same bytes `GET /runs/{id}/output` serves. It carries nothing else: no recording, no pane snapshot and no lifecycle events. For the lifecycle, follow [`GET /runs/{id}/events`](../sdk.md#following-a-runs-lifecycle).

## Recorded runs on Kubernetes

- A recorded task run on a Kubernetes runner of 0.11.0-rc.12 or later streams like any other run. Its session recorder copies what it records to the agent container's log, which is the run's stdout.
- The agent runs on a terminal under the recorder, so lines carry the colours and `\r` redraws a terminal shows, as a Docker run's do.
- A copy that stops early, because the recorded cast did not decode or the recorder was cut off, ends without its closing line: what streamed stands, and `end` says `complete` false.
- The reader follows the container log. A follow that ends while the agent runs on, as one closed during minutes of silence can, is opened again from the log's start and read on past what was already copied, once the bytes read again match those copied (by digest), so what the agent prints after the silence still streams.
- A log the kubelet rotated before the copy finished reads incomplete, whether it rotated while the agent ran or before the exited agent's log was read again: a read then holds only the newest file, which cannot show that the copy reached the log's end. A pod deleted before the agent's log is read to its end, before the first read included, as a killed run's can be, ends the copy incomplete.
- When a recorded run's stdout ends incomplete, its recording fills the row once uploaded, or at a read, if the recording's output begins with every byte of the row, in the same mask scope, and goes on. `GET /runs/{id}/output` then serves `source` `recording`, `incomplete`. A complete capture that arrives later, such as the one a replica that took the run over writes, replaces it.
- From 0.12.1 the copy's opening and closing lines carry a random word the recorder draws for that run. The task never sees it, so a closing line the task prints is output, and `complete` true means the recorder copied to the end. The word is no defence against a task that attacks the recorder itself: both run as the same user. The session recording is the reference for what the terminal showed.
- With an older runner or agent image the closing line is plain, so a copy cut short just after the task printed that line's text reads as complete.
- The recorder writes its own diagnostics, such as a failed upload of the recording, to stderr, and the container log holds stderr and stdout together. A diagnostic can land among the output and read as part of it. After a closing line with the random word, everything is dropped. After a plain one the reader drops only lines that start with `wardyn-rec: `, up to 4 KiB a line and 16 KiB in all, and any other line makes a copy that was whole read as incomplete.
- An agent image older than 0.11.0-rc.12 makes no copy. Nothing streams, `end` says `complete` false, and `GET /runs/{id}/output` answers empty and `incomplete` until the run's recording fills the row. The recording still replays.

It refuses a run that `GET /runs/{id}/output` refuses, with the same answer, and adds these:

| Answer | When |
|---|---|
| `409` `run_output_interactive` | The run is interactive. |
| `409` `run_output_not_captured` | The run keeps no stdout of its own: its runner is a Kubernetes runner older than 0.11.0-rc.12 under the session recorder, or its policy sets [`recording_output: recording-only`](../POLICIES.md#recording_output). |
| `409` `run_output_not_kept` | A live run with no tail on this replica and no chunk store behind it, as with `WARDYN_RUN_OUTPUT_PERSIST=off` on another replica. |
| `400` `run_output_cursor_invalid` | The cursor is not `<generation>:<offset>`. |
| `422` `event_stream_cap` | The caller already holds 32 streams. The cap is shared with the events stream. |

## The wire format

```
retry: 1000
: open

id: 3:1820
event: output
data: {"offset":1800,"text":"Cloning org/repo...\n"}

: keepalive

id: 3:1820
event: end
data: {"state":"COMPLETED","cursor":"3:1820","complete":false}
```

This connection opened after the front of the kept tail was trimmed, so its first line starts at offset 1800 with no `gap`, and `complete` is false: the stream did not deliver bytes `[0,1800)`.

- An `output` event is one line, with `text` including its `\n`. `offset` is the line's first byte within its capture, and `id` is the cursor just past it.
- `text` is JSON, so `\r` and invalid UTF-8 (sent as U+FFFD) cannot break the framing. Resume from `id`, never by counting `text`.
- A line goes out when its `\n` has arrived, at the next release. Lines are released once a second.
- A partial line goes out after one second with no `\n`. A line over 16 KiB is split.
- Neither split cuts a UTF-8 character: the bytes of one still arriving wait for the rest. Bytes that never become a character by the end of the capture go out in the last line, as U+FFFD, as `GET /runs/{id}/output` sends them.
- A `: keepalive` comment comes every 15 seconds.
- The stream closes after 5 minutes, so the reconnect meets the authorization again.

## Cursors and gaps

A cursor is `<generation>:<offset>`. Send it as `Last-Event-ID`, or as `?cursor=`. The header wins. With neither, the stream starts at the front of what the server keeps.

The generation names one capture of the run's stdout. A new one starts when another server takes the run over, or when the run is revived. Offsets count within a capture.

| `gap` reason | Meaning |
|---|---|
| `trimmed` | `[from,to)` is no longer kept: the reader fell behind the tail the server keeps. |
| `dropped` | The capture's queue dropped `[from,to)` while its writes were failing. |
| `restarted` | The cursor named another capture. `from` and `to` are where the new capture's kept bytes begin, and they follow. |

A cursor of any other generation, lower or higher, restarts the stream on the current capture. It never wedges, and it never moves back to an older capture.

## The end

`end` is always last, and the stream closes after it. Its `state` is the run's state and `cursor` is the last cursor the stream released.

`complete` is true only when the stream itself delivered, with no gap, every byte up to the total of the run's final stdout capture, and that capture was not incomplete and not a capture gap.

A connection opened with a cursor vouches only for the bytes after that cursor: the server takes the bytes before it as delivered. A reader that reconnected may call the whole output complete only when the last `end` says so, no earlier connection sent a `gap`, and its first connection opened with no cursor and sent its first line at offset 0. A first connection's front that was already trimmed sends no `gap`; its first line simply starts later. The SDK applies this rule for you.

When `complete` is false, read `GET /runs/{id}/output` for the final answer; it applies the same gate. A recording or pane row, a row withheld from you, a capture older than this release, a capture that never became final within 30 seconds of the run ending, and an expired tail all end this way. The stream does not tell them apart, because `GET /runs/{id}/output` withholds some of them from some readers.

To know that nothing more will arrive, read `flushed` on `GET /runs/{id}/output`. It is never true on `stdout` that is `incomplete`, which a kill can leave, since a complete capture or the run's recording may still replace it: on such a run, wait for `complete` on `GET /runs/{id}/output` instead.

## Who may follow, and when it stops

The opening runs the same checks as `GET /runs/{id}/output`: the run's owner, its sponsor or an admin, a portal's delegated reader through its pin, and the run's data-out rule. Before every release the stream checks them again on fresh reads, along with the run, the erasure of its output and the masking coverage of what it is about to send. A check that fails ends the stream with no further byte, and the reconnect meets the opening and gets its audited answer.

A role held in the request is read again at the next opening, at most 5 minutes later.

## Replicas and persistence

- The replica that runs the sandbox reads its own memory. Another replica reads the chunks the first writes, so its lines arrive about a second later.
- With `WARDYN_RUN_OUTPUT_PERSIST=off`, only the replica that holds the run's tail serves a live run. Another answers `409`.
- A restarted server starts a new capture, so an old cursor restarts.

## Following from a script

Reconnect with the last `id` of a frame you received whole. This loop keeps it in a file, and prints each event's JSON; a frame cut before its blank line is dropped, and the reconnect sends it again. A refusal (a `4xx` other than `408` or `429`) will not change on a retry, so the loop prints its body and status and stops; an interrupted stream, a timeout, a `429` and a `5xx` resume from the cursor:

```sh
state=$(mktemp)
until [ -e "$state.end" ]; do
  : > "$state.hdr"
  curl -sN -D "$state.hdr" -H "Authorization: Bearer $WARDYN_TOKEN" -H "Last-Event-ID: $(cat "$state")" \
    "$WARDYN_URL/api/v1/runs/$RUN/output/stream" |
  {
    id= ev= data=
    while IFS= read -r line || [ -n "$line" ]; do
      case "$line" in
        "{"*) printf '%s\n' "$line" >&2 ;; # a refusal's JSON body; no event line starts with {
        id:*) id=${line#id: } ;;
        event:*) ev=${line#event: } ;;
        data:*) data=${line#data: } ;;
        "")
          # A blank line closes a frame: only now is it delivered, so the cursor moves and the end counts.
          if [ -n "$data" ]; then
            printf '%s\n' "$data"
            [ -z "$id" ] || printf '%s' "$id" > "$state"
            [ "$ev" != end ] || : > "$state.end"
          fi
          id= ev= data= ;;
      esac
    done
  }
  code=$(awk '/^HTTP\//{c=$2} END{print c+0}' "$state.hdr")
  case "$code" in
    408|429) ;;
    4??) echo "stopped: the server refused the stream (HTTP $code)" >&2; exit 1 ;;
  esac
  sleep 1
done
```

## The SDK and the CLI

```go
end, err := c.RunOutputStream(ctx, runID, "", func(ev client.RunOutputEvent) error {
    if ev.Type == client.RunOutputGap {
        log.Printf("gap %s: %d-%d", ev.Reason, ev.From, ev.To)
        return nil
    }
    fmt.Print(ev.Text)
    return nil
})
if err == nil && !end.Complete {
    out, _ := c.RunOutput(ctx, runID, 0)
    fmt.Print(out.Output)
}
```

`RunOutputStream` reconnects with the last cursor `fn` accepted, and its end is complete only when no connection of the call delivered a gap or began past the front of its capture. A connection with no event and no keepalive for 45 seconds is cut, and three in a row that end that way return a `*StreamStalledError` with the last cursor.

`wardyn run output --follow <run-id>` (`-f`) streams the same lines to standard output and its notes to standard error. On a terminal it escapes control characters unless you pass `--raw`. It takes neither `--tail` nor `--json`. It exits 0 after `end`, and non-zero for a refusal, or for a stall, printing the cursor.

## Behind a proxy or load balancer

The stream opens with `retry: 1000` and a `: open` comment, and sends `Content-Type: text/event-stream`, `Cache-Control: no-cache, no-transform` and `X-Accel-Buffering: no`.

- The proxy must not buffer or compress `text/event-stream`.
- Its idle timeout must be longer than 15 seconds, the keepalive.
- The SDK treats 45 seconds with no keepalive as a dead link and reconnects, and returns `StreamStalledError` after three such connections in a row.
