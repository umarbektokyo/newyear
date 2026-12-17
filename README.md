# Most likely to…

A tiny live party game. The host screen shows a random "who is most likely to…" question,
everyone votes from their phone by tapping a name, and the host reveals a bar chart of the result.
A running table shows who won the most questions overall.

One static Go binary (standard library only), UI embedded, votes saved to a JSON file.

## Quick start

```bash
cp .env.example .env && chmod 600 .env   # set HOST_PIN
go build -o mostlikely . && ./mostlikely
```

- Players open the address printed in the log (also shown on the host screen), e.g. `http://192.168.1.20:8080`.
- The host opens `/host` on a laptop or TV and enters the PIN.
- Try it alone with a fake crowd: `DEMO=1 ./mostlikely` (host PIN is `demo` in this mode).

## How a round works

1. A random question appears (no repeats until all have been asked).
2. Everyone taps a name. One vote per device; tapping another name changes it until the host reveals.
3. Host presses **Reveal results** (or `Space`). Results stay hidden until then, enforced on the server.
4. Host presses **Next question**. Ties give every tied person a win.

Host extras: skip a question, type your own question, reset everything (second click to confirm).

## Settings

| Setting | Where | Default | Meaning |
|---|---|---|---|
| `HOST_PIN` | `.env` | random per run (printed in the log) | PIN for `/host` |
| `PORT` | `.env` | `8080` | HTTP port |
| `DEMO` | `.env` | off | `1` adds 9 fake votes per question and PIN `demo` |
| `DATA_DIR` | env | `data` (`/data` in Docker) | Where state and overrides live |
| `data/people.txt` | file | built-in list | One name per line |
| `data/questions.txt` | file | built-in 32 questions | One question per line |

Edit the two text files and restart; no rebuild needed. Lines starting with `#` are ignored.

## Login

Only the host screen is protected: the PIN sets an HttpOnly cookie for 30 days. After 5 wrong tries
from one address, login is blocked for a minute. Players need nothing.

## Data and backups

`data/state.json` (mode 600) holds every round and vote, so a restart keeps the game. Copy that file
to back it up; delete it (or use Reset) to start fresh. Votes are anonymous: only a random per-device id
is stored.

## Docker

```bash
docker compose up -d --build
```

Multi-stage build to `scratch`, non-root user, `-healthcheck` flag, data in `./data`.

## Files

| File | Purpose |
|---|---|
| `main.go` | Server, game state, API, host auth |
| `main_test.go` | Tests for hidden results, ties, repeats, empty lists |
| `static/index.html` | Player (phone) page |
| `static/host.html` | Host screen |
| `static/style.css` | Shared dark theme |
| `questions.txt`, `people.txt` | Built-in defaults |

## API (all JSON)

`GET /api/state?voter=ID`, `POST /api/vote`, `GET /api/info`, and host-only
`POST /api/host/{login,logout,reveal,next,skip,question,reset}`.
The app makes no outside requests; the only network use is serving your Wi-Fi.

## How a game goes

1. Open `/host`, enter the host PIN. The screen shows a big game PIN.
2. Players open the site, type the game PIN and a nickname, and wait in the lobby.
3. Host presses **Start game** (or Space). Everyone votes; results stay hidden until **Reveal**.
4. **Next question** picks a random unused question. "More" has skip, your own question, and a new game.

Settings: `HOST_PIN`, `GAME_PIN` (both in `.env`), `PORT`, `DEMO=1`. Edit `data/people.txt` and `data/questions.txt` to override the built-in lists.
