# granola

![granola-cli: your Granola meetings, from the terminal. A terminal window shows a search for "pricing discount" with two matching meetings.](assets/social-preview@2x.png)

Read your [Granola](https://www.granola.ai/) meetings from the terminal: list them, open one with its notes, summary and transcript, and search everything offline.

One Go binary with no runtime dependencies, for macOS, Linux and Windows. Built for people and for coding agents.

```console
$ granola search pricing discount
2 of 214 meetings match pricing + discount (last sync 12m ago)

a1b2c3d4  2026-11-28  Acme renewal call
  [summary] - Agreed a 15% pricing discount for a two-year term
  [transcript 14:22:07] What about pricing? If we sign for two years, is there a discount?

e5f6a7b8  2026-11-20  Q4 planning
  [notes] Follow up on the pricing discount policy
```

> **Unofficial.** Not affiliated with Granola Labs, Inc. This tool talks to Granola's private API, the one the desktop app uses. That API is undocumented and can change or break without notice.

> **Status: early.** Sign-in, sync, search and reading meetings have been checked against the live service on macOS. On Linux and Windows the test suite passes in CI, but nobody has used the CLI there by hand yet.

## Why

The Granola MCP answers a simple question in several slow round trips: find the meeting, read the notes, search the transcript. This CLI does two things differently.

- **It keeps a local copy.** `granola sync` downloads your meetings and transcripts once. After that, `granola meetings`, `granola search` and every `--cached` command answer instantly, with no network. With [auto sync](#auto-sync) on, the CLI keeps that copy fresh for you.
- **One call returns everything.** `granola meeting <id>` gives you the people, your notes and the AI summary together, and the transcript too with `--transcript`.

It is read-only by design. It cannot edit notes, folders or sharing.

## Quick start

[Install](#install) the CLI first, then:

```bash
granola auth login                      # sign in through the browser, once
granola sync                            # download meetings and transcripts
granola search pricing discount         # search everything, offline
granola meetings --since 7d             # list the last week
granola meeting a1b2c3d4 --transcript   # one meeting, everything in one call
```

Run `granola sync` again whenever you want the newest meetings. It reads the list of meetings again and downloads only the transcripts that are new or changed. Or turn on [auto sync](#auto-sync), and listing and searching do it for you.

```bash
granola sync && granola meetings --date today
```

## Commands

| Command | What it does |
| --- | --- |
| `granola auth login` | Sign in through the browser. Google by default, `--provider microsoft` for Microsoft |
| `granola auth status` | Check the session against Granola |
| `granola auth logout` | Sign out and delete the local copy |
| `granola meetings` | List meetings, newest first |
| `granola meeting <id>` | Show one meeting: people, your notes and the AI summary |
| `granola transcript <id>` | Print the full transcript |
| `granola sync` | Download or refresh the local copy |
| `granola search <query>` | Search titles, notes, summaries and transcripts in the local copy |
| `granola config` | Show the settings. `granola config auto-sync on` turns on [auto sync](#auto-sync) |
| `granola setup` | Ask whether to turn on auto sync. The installer runs it |
| `granola folders` | List folders |
| `granola workspaces` | List workspaces |
| `granola commands` | Print the command catalog as JSON |
| `granola licenses` | Print the CLI's license |

Run `granola help` for the same list with every flag.

### List meetings

```bash
granola meetings                             # the 20 most recent
granola meetings --limit 50
granola meetings --date yesterday
granola meetings --since 2026-11-01 --until 2026-11-30
granola meetings --search standup            # title contains "standup"
granola meetings --attendee sarah            # name or email contains "sarah"
granola meetings --folder "Sales Calls"      # folder name or ID
granola meetings --workspace Acme            # workspace name or ID
granola meetings --dedupe                    # one note per calendar event
granola meetings --live                      # read Granola, not the local copy
```

```console
$ granola meetings --since 7d
ID        DATE              TITLE
a1b2c3d4  2026-11-28 14:00  Acme renewal call
9c8d7e6f  2026-11-27 10:30  Weekly sync
```

Filters combine. Meetings are ordered by their calendar start time.

**Where the list comes from.** Once `granola sync` has run, `granola meetings` reads the local copy. That is instant, works offline, and includes the meetings teammates recorded and shared. It is as current as your last sync, and the last line of the output says when that was.

| Flag | Reads | Use it when |
| --- | --- | --- |
| none | the local copy, or Granola before the first sync | everyday listing |
| `--live` | Granola | you need a meeting from after the last sync, without syncing |
| `--cached` | the local copy only | the command must never touch the network |

**One call, two notes.** When two people record the same call, Granola keeps a note for each. `--dedupe` shows one per calendar event: yours if you recorded it, otherwise the first one created. In JSON, `other_recordings` on the kept note lists the IDs it left out.

### Read a meeting

```bash
granola meeting a1b2c3d4                 # people, notes, summary
granola meeting a1b2c3d4 --transcript    # and the transcript
granola meeting a1b2c3d4 --cached        # from the local copy, no network
```

The output is Markdown: a title, the date and attendees, then `## Notes`, `## Summary` and, if asked for, `## Transcript`.

### Read a transcript

```bash
granola transcript a1b2c3d4
granola transcript a1b2c3d4 --timestamps
granola transcript a1b2c3d4 --source them    # only the other side of the call
```

Granola records which audio source spoke, not who: the recorder's microphone, and everyone else on the call.

- **In your own notes** the two sides are labeled `Me` and `Them`.
- **In a note a teammate recorded**, the microphone is theirs. Their side carries their name, such as `Maria Lopez:`, and `Them` is everyone else, which may include you.

`--source me` always means the microphone side. In JSON, `speakers` says who each `source` value is. The CLI learns which notes are yours during `granola sync`. Before the first sync, the microphone side always carries the recorder's name.

### Sync and search

```bash
granola sync                       # everything; later runs skip the transcripts they have
granola sync --since 3m            # only the last three months
granola sync --no-transcripts      # notes and summaries only, much faster
granola sync --full                # download every transcript again

granola search pricing discount              # both words, close together
granola search "pricing discount"            # the exact phrase
granola search "next steps" budget           # a phrase and a word
granola search onboarding --in notes         # titles, notes and summaries only
granola search "next steps" --in transcript  # spoken words only
granola search budget --since 30d --limit 20
```

Search is literal and case-insensitive.

- **Words** must all appear close together: in the title, on one line of the notes or summary, or within three consecutive transcript lines.
- **Words in quotes** are a phrase: they must follow each other exactly. In a transcript a phrase may run from the end of one line into the next, because speech is cut into lines wherever the speaker paused.

The first line of the result shows how the search was read: `pricing + discount` for two words, `"pricing discount"` for a phrase. When a phrase is found nowhere but its words are close together somewhere, the result says how many meetings the search without the quotes finds.

Results rank title matches first, then notes and summaries, then transcripts.

Search covers what was synced. Run `granola sync` to pick up new meetings, or turn on auto sync.

### Auto sync

Auto sync is off until you turn it on. With it on, you no longer run `granola sync` yourself:

```bash
granola config auto-sync on    # or off
granola config                 # show the setting
```

`granola meetings` and `granola search` then look at the age of the local copy first. When it is more than 5 minutes old they sync, then answer. While that runs they print `Checking Granola for new meetings...` to stderr. A sync that just ran is not repeated, so several commands in a row cost one sync.

- **It repeats your last sync.** After `granola sync --since 3m` or `granola sync --no-transcripts`, an automatic sync keeps to the same limits. It never downloads more than you chose to keep.
- **It needs a first sync.** Auto sync refreshes a local copy. It does not make one: run `granola sync` once.
- **A copy from release 0.1.0 needs one more.** That release did not record what its sync covered. Until you run `granola sync` once on a newer release, auto sync sends nothing and the command shows a warning that says so.
- **`--cached` never syncs.** `granola meetings --cached`, `granola meeting <id> --cached` and `granola transcript <id> --cached` send nothing to Granola, with auto sync on or off.
- **A failed sync does not stop the command.** Offline, for example, the command answers from the copy it has and puts a warning above the result, and in `warnings` in JSON. It tries again after 5 minutes. A sync that worked only in part, for example when one transcript failed to download, shows its warnings the same way.
- **What it costs.** Each sync asks Granola for the whole list of meetings again: one request per 100 meetings you recorded, one per 50 shared with you, and one per new or changed transcript. The larger the account, the longer that one command waits.

The installer asks about auto sync once, when a person runs it at a terminal. See [Install](#install).

### IDs and dates

- **IDs** are a full meeting ID or any unique prefix of one, such as the 8 characters the listings show.
- **Dates** are `YYYY-MM-DD`, `today`, `yesterday`, or an age such as `7d`, `2w` or `3m`. `--until` includes the whole day it names.

## For scripts and agents

Add `--json` or `--agent` to any command. Both write JSON to stdout.

| Flag | On success | On failure |
| --- | --- | --- |
| `--json` | `{"ok": true, "data": ...}` | `{"ok": false, "error": {"code", "message", "hint"}}` |
| `--agent` | the bare data | the same error object |

```bash
granola --agent meetings --since 7d | jq -r '.meetings[] | "\(.id) \(.title)"'
granola --agent search renewal --limit 5
granola --agent meeting <id> --transcript
```

JSON output carries full meeting IDs. Pass those back instead of prefixes: a full ID never needs a lookup.

| Exit code | Meaning |
| --- | --- |
| `0` | Success |
| `1` | Error |
| `2` | Wrong usage, or an ambiguous ID prefix |
| `3` | Sign-in required, or the session was replaced |
| `4` | Not found |

`granola meetings` describes its own result:

| Field | Meaning |
| --- | --- |
| `source` | `local` or `live`: where the list was read from |
| `last_sync` | when the local copy was last synced. Present when `source` is `local` |
| `complete` | `false` when meetings may be missing. See `warnings` for why |
| `warnings` | for example: the folders could not be read, so shared meetings are missing |
| `hidden_duplicates` | with `--dedupe`, how many notes were left out |

A local listing is `complete` only after the latest sync covered the whole account without a date filter. A live listing is not when it reaches the 10,000-meeting cap, or when shared meetings could not be read.

Each meeting carries these fields besides its title, date and people:

| Field | Meaning |
| --- | --- |
| `creator` | who recorded the note. This is not the calendar organizer |
| `recorded_by_me` | whether the note is yours. Absent before the first sync |
| `owner_id` | the recorder's Granola user ID |
| `calendar_event_id` | the same in every note of one calendar event. Group by it to find duplicate recordings |

**Searching.** `granola search` says how it read the query: `terms` lists the words and phrases, a phrase being a term with a space in it. Pass the words as separate arguments, `search renewal pricing`, unless you mean an exact phrase: one quoted argument, `search "renewal pricing"`, only matches those words in that order. When a phrase is found nowhere but its words are close together somewhere, `hint` says how many meetings the search without the quotes finds.

**Reading many meetings.** Run `granola sync` once, then add `--cached` to `granola meeting` and `granola transcript`. Each call then takes milliseconds and sends nothing to Granola.

**Auto sync.** With [auto sync](#auto-sync) on, `granola meetings` and `granola search` may sync before they answer. Their JSON is the same. `warnings` says when that sync failed, when it worked only in part, and when auto sync is waiting for one `granola sync`. After a failed sync the data comes from the older copy. `granola search` has a `warnings` field only when there is a warning.

## Install

macOS and Linux:

```bash
curl -fsSL https://raw.githubusercontent.com/kevinngr/granola-cli/main/scripts/install.sh | sh
```

Windows (PowerShell):

```powershell
irm https://raw.githubusercontent.com/kevinngr/granola-cli/main/scripts/install.ps1 | iex
```

The script downloads the binary for your machine from the [latest release](https://github.com/kevinngr/granola-cli/releases/latest), verifies it against the release checksums, and installs it. Run it again to update.

- **macOS and Linux:** the binary goes to `~/.local/bin`. If your shell does not find `granola` afterwards, add that folder to your PATH: the script prints the line.
- **Windows:** the binary goes to `%LocalAppData%\Programs\granola`, and the script adds that folder to your PATH. Open a new terminal to use it.

At the end the script asks one question: whether to turn on [auto sync](#auto-sync). It asks only when a person runs it at a terminal, and only until they have answered once. Without an answer auto sync stays off.

| Setting | Effect |
| --- | --- |
| `GRANOLA_VERSION=v0.1.0` | Install that release instead of the latest |
| `GRANOLA_BIN_DIR=/some/dir` | Install there instead of `~/.local/bin` (Windows: `%LocalAppData%\Programs\granola`) |
| `GRANOLA_AUTO_SYNC=on` | Turn auto sync on, or with `off` leave it off, without the question |

A setting goes in front of the shell that runs the script, for example `curl -fsSL ... | GRANOLA_VERSION=v0.1.0 sh`.

**Step by step:** [INSTALL.md](INSTALL.md) walks through the install, sign-in and the first result, with fixes for the common failures.

**Coding agents:** follow [INSTALL.md](INSTALL.md). Do not pipe a download into a shell: save the script to a file, read it, then run it. To hand the install to an agent, tell it:

> Install the granola CLI by following https://raw.githubusercontent.com/kevinngr/granola-cli/main/INSTALL.md

<details>
<summary>Other ways to install</summary>

Download a binary yourself from the [releases page](https://github.com/kevinngr/granola-cli/releases), check it against `checksums.txt`, and put it on your PATH. On macOS, a binary downloaded with a browser is quarantined: clear that with `xattr -d com.apple.quarantine granola`.

With Go 1.24 or newer:

```bash
go install github.com/kevinngr/granola-cli/cmd/granola@latest
```

A binary built this way reports its version as `dev`.

From a clone:

```bash
git clone https://github.com/kevinngr/granola-cli.git
cd granola-cli
make install        # builds and installs granola to ~/go/bin
```

</details>

## Sign-in

`granola auth login` opens Granola's sign-in page in your browser.

1. Sign in as usual.
2. The browser lands on a page titled "Opening Granola". Leave it open.
3. Copy that page's full address, paste it into the terminal and press Enter.

On macOS, sign-in opens in your default browser. If that browser can list its tabs, as Chrome, Brave and Safari can, the CLI reads the address from the open tab itself and step 3 is not needed. macOS asks for Automation permission the first time. With any other browser you paste the address. `--no-auto-callback` turns the reading off.

The CLI gets its own session. It does not read or change the desktop app's stored login.

## Your data on disk

| What | macOS | Linux | Windows |
| --- | --- | --- | --- |
| Session `credentials.json`, settings `settings.json` | `~/.config/granola-cli/` | `~/.config/granola-cli/` | `%AppData%\granola-cli\` |
| Local copy of meetings | `~/Library/Caches/granola-cli/` | `~/.cache/granola-cli/` | `%LocalAppData%\granola-cli\` |

`GRANOLA_HOME=/some/dir` moves both under one directory.

- **The session is stored in a private file.** The CLI uses mode `0600` on macOS and Linux. On Windows it creates files with a user-only access control list and rejects shared storage directories.
- **The local copy is plain JSON.** It holds your notes and transcripts, so treat that directory like the meetings themselves.
- **Each API origin has its own session.** The session is only used with the server that issued it. With `GRANOLA_API_URL` set to another server, the CLI is simply not signed in there, and never sends that server your Granola tokens.
- **Each Granola account has its own copy.** Signing in as someone else starts from an empty copy and never shows the previous account's meetings.
- **Signing out deletes it.** `granola auth logout` removes the session and that account's local copy together. The settings stay.

## Running commands at the same time

Commands can run in parallel, for example several agents at once. They coordinate through operating-system file locks, which are released when a process exits, even after a crash.

- Sign-in, sign-out and token refresh never interleave.
- If you sign out, or sign in again, while a command is running, that command stops with `SESSION_REPLACED` and writes nothing to the local copy. This applies even when you sign in again as the same account. Run the command again.
- Only one `granola sync` runs per account. A second one exits at once with `SYNC_RUNNING`. An automatic sync that meets a running one steps aside: its command answers from the local copy, with a warning.

## Limits

- **Read-only.** No editing of notes, folders or sharing.
- **Shared meetings need a folder.** Granola's own listing returns only the meetings you recorded. The CLI finds the ones teammates shared through the folders you can see. A shared meeting that sits in no folder is not found.
- **A live listing is slow on a shared account.** `granola meetings --live` reads every meeting before it sorts and applies `--limit`, and Granola only returns shared meetings with their full content. Expect about 1.5 seconds per 100 shared meetings. The local copy answers the same question in a fraction of a second.
- **The local copy is as old as the last sync.** A meeting from after it appears once you run `granola sync`, or with `--live`. With [auto sync](#auto-sync) on, that is at most 5 minutes behind for `granola meetings` and `granola search`.
- **IDs from the Granola MCP do not work.** The MCP server names meetings with IDs such as `not_1a2b3c`. Granola's API, which the CLI uses, has its own IDs and no way to convert. Find the meeting by title or date instead.
- **Short IDs can cost a lookup.** After a full `granola sync`, a prefix of 8 or more characters is resolved from the local copy for free. A shorter prefix, or any prefix before a full sync, is first checked against the whole account.
- **No upcoming meetings.** Only meetings that already have a note.
- **Speakers are not named.** A transcript has two sides only: the recorder's microphone, and everyone else.

## Troubleshooting

| Problem | What to do |
| --- | --- |
| `AUTH_REQUIRED` | Run `granola auth login` |
| `NOT_SYNCED` | Run `granola sync` before searching |
| `Warning: Auto sync failed ...` | The command still answered, from the older local copy. The warning names the cause. `granola config auto-sync off` stops the attempts |
| `Warning: Auto sync is waiting for you to run granola sync once ...` | The local copy was last synced by release 0.1.0, which did not record what its sync covered. Run `granola sync` once |
| `AMBIGUOUS_ID` | Use more characters of the ID |
| `UNSUPPORTED_ID` | That ID comes from the Granola MCP. Find the meeting with `granola meetings --search` or `--date` |
| `LOOKUP_INCOMPLETE` | The CLI could not check every meeting for a short ID. Use the full ID, or run `granola sync` |
| `SESSION_REPLACED` | The session changed while the command ran. Run it again |
| `AMBIGUOUS_WORKSPACE` | Two workspaces share that name. Use the ID from `granola workspaces` |
| `RATE_LIMITED` | Granola asked the CLI to wait longer than it will. Wait, then run the command again |
| `API_ERROR` or "unexpected response" | Granola's private API may have changed. Retry, then run with `GRANOLA_DEBUG=1` |

`GRANOLA_DEBUG=1` logs each API request to stderr: path, status, size and duration. `GRANOLA_DEBUG=2` also logs the start of each response body, which contains meeting content, so check it before sharing. Tokens and sign-in responses are never logged.

## Development

```bash
make build     # bin/granola
make check     # gofmt, vet and tests
make cross     # one binary per platform in dist/
make dist      # the release files: every binary plus checksums.txt
```

The tests run against a simulated Granola server, so they need no account and no network.

| Path | Contents |
| --- | --- |
| `cmd/granola` | Entry point |
| `internal/cli` | Commands, flags and output |
| `internal/api` | Client for Granola's private API |
| `internal/auth` | Browser sign-in and token refresh |
| `internal/store` | The local copy and search |
| `internal/render` | Notes and summaries to Markdown |
| `internal/lock` | Cross-process file locks |
| `internal/config` | File locations and the stored session |

### Releasing

Push a tag such as `v0.1.0`. The release workflow runs the checks, builds the binaries for macOS, Linux and Windows on Intel and ARM, and publishes them with `checksums.txt`.

To try an installer change before tagging:

```bash
make dist && GRANOLA_DIST_DIR=dist sh scripts/install.sh
```

## License

[MIT](LICENSE).
