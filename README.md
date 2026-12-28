# CS2 Demo Extractor

Unpacks a whole folder of FACEIT CS2 demos at once and gives each one a readable name.

`1-8f3c21ab-b0d0-4471-b25c-0e7468ab1eb1-1-1.dem.zst` becomes `mirage_2026-12-21_8f3c21ab.dem`

## Use it

1. Download demos from FACEIT match rooms as usual ("Watch demo").
2. Start `CS2 Demo Extractor.exe`. It lists the demos in your Downloads folder with their new names. Nothing changes yet. The list follows the folder: new downloads appear, deleted ones disappear.
3. Click **Extract**. The demos go to `Downloads\CS2 Demos`, or any folder you choose.

Windows may show "Windows protected your PC" because the program isn't signed. Choose **More info**, then **Run anyway**, or build it yourself (see below).

- Reads `.dem.zst`, `.dem.gz`, `.dem.bz2`, `.zip` and loose `.dem` files. Loose `.dem` files are moved, not copied.
- Never overwrites a demo. Archives stay where they are, unless you choose in Settings to move them to an "Extracted archives" folder or to the Recycle Bin.
- **Clean up** sends downloads you no longer need to the Recycle Bin, after showing which ones. It only offers files whose demos are all in your demo folder.
- Finished demos fold away. **Clear** and the × on a row take demos off the list without touching the files (Settings brings them back).
- Recognises a renamed copy such as `nuke1.dem` when the same match is there with its ID, and gives it the right date and teams.
- Skips demos that were already extracted, and second downloads of the same match.
- Reports broken downloads instead of leaving half a demo behind.
- "Extract new downloads automatically" handles new demos while the window is open.
- Writes `demos.csv` next to the demos: file, map, date, length, teams, match ID, server.

## Find matches by player or team

The **Find matches** tab lists what a FACEIT player or team played in the last 30 days, with map, score and teams, and shows which demos you already have. It needs the free API key described below.

1. Choose **Player** or **Team** and type the name or ID, or paste a link to the FACEIT page. It works for anyone, so also for the next opponent. When several teams share a name, you pick by roster.
2. Pick matches and click **Open match rooms**. They open in your browser, ten at a time.
3. Click "Watch demo" in each room. The app extracts and names each demo as it arrives in your "Demos from" folder.

The app can't press "Watch demo" for you: FACEIT only gives download access to approved partners, and applications are closed (December 2026).

FACEIT has no list of a team's matches, so the app reads the history of every **current** member and keeps the matches that were entered as this team, plus queue matches five of them played together. Matches played only by people who have since left the team are missing.

## Where the date comes from

A CS2 demo stores its map but **no date**. The app has two sources:

| Source | In the name | Needs |
|---|---|---|
| FACEIT match start time | `mirage_2026-12-21_...` | a free API key |
| The time the file was downloaded | `mirage_2026-12-24dl_...` | nothing |

`dl` means "download date, the match may be older". To get match dates, sign in at [developers.faceit.com](https://developers.faceit.com), create an app with a **server side** API key, and add it in the window. Demos that already have a `dl` name are then offered for renaming.

The key is stored as plain text in `%AppData%\cs2-demo-extractor\config.json` and is only sent to FACEIT.

## Names

Pick a preset in Settings or write your own with `{map}` `{date}` `{time}` `{team1}` `{team2}` `{id}`. A part in square brackets is left out when it has no value: `{map}_{date}[_{team1}_vs_{team2}]_{id}`. `{time}` and the teams need the FACEIT key. Names never contain spaces, so `playdemo` works with them.

## Updates

The app asks GitHub for a newer version when it starts (switch in Settings) and shows an **Update** button. Installing downloads the release, compares it with the SHA-256 that GitHub recorded at upload, tries the new program, swaps it in and restarts. If the new version doesn't start, the old one is put back. Nothing about you or your demos is sent.

### Publishing a version

1. Change `version` in `main.go` and the numbers in `winres/app.rc`, then build (see below).
2. Zip the .exe as `cs2-demo-extractor-v1.4.0.zip`. **The version is read from this file name**, so it must match `main.go` and have three numbers.
3. Create a GitHub release with that zip attached. Its notes are shown in the app. Drafts and pre-releases are not offered, so you can test one first.

Whoever can publish a release here can send a program to everyone who updates, so protect the GitHub account with two-factor login.

## Use the list in Python

```python
import pandas as pd
demos = pd.read_csv("demos.csv")
mirage = demos[(demos.map == "mirage") & (demos.date_source == "FACEIT match time")]
```

## Build and test

Needs [Go](https://go.dev/dl/) 1.24 or newer. Run `build.bat`, or:

```
go test ./...
go build -trimpath -ldflags "-s -w -H windowsgui" -o "CS2 Demo Extractor.exe" .
```

| File | Job |
|---|---|
| `demo.go` | reads map, server and length from a demo |
| `source.go` | finds and opens demos in archives |
| `name.go` | builds file names |
| `faceit.go` | asks the FACEIT Data API for match times |
| `lookup.go`, `team.go` | find a player's or team's matches and open their rooms |
| `engine.go` | scan and extract |
| `list.go` | follows the folder, hides and cleans up |
| `update.go` | checks for, verifies and installs new versions |
| `index.go` | `demo-index.json` and `demos.csv` |
| `server.go`, `web/` | the window, served to this PC only and protected by a one-time token |

Not affiliated with FACEIT or Valve.
