# outages-fetcher

Reads the public shutdown schedules of two DTEK networks and of Zhytomyroblenergo and serves them as JSON files for the server of [outages](https://github.com/andriykohut/outages), an app that shows Ukrainian power outage schedules.

| Region | Page | File |
|---|---|---|
| Odesa oblast | [dtek-oem.com.ua](https://www.dtek-oem.com.ua/ua/shutdowns) | `odesa.json` |
| Kyiv oblast | [dtek-krem.com.ua](https://www.dtek-krem.com.ua/ua/shutdowns) | `kyiv-region.json` |
| Zhytomyr oblast, off by default | [ztoe.com.ua](https://www.ztoe.com.ua/unhooking-search.php) | `zhytomyr.json` |

This is an independent project. It is not affiliated with or endorsed by DTEK or Zhytomyroblenergo.

## How it works

- About every five minutes it reads the regions, one after the other. After a failure it waits about 5, 5, 10, 15 and then 30 minutes, for each region on its own. Every wait is up to a fifth shorter or longer, at random.
- To go easy on DTEK's servers, `http` loads the whole page only about every 13 minutes, and at the start of a day. In between it sends the small request with which the page itself looks for a new schedule, and loads the page unless the answer is "no change". That answer leaves out the banner, so a new banner can be noticed up to 15 minutes late.
- `lightpanda` loads the whole page every time, but not its scripts.
- From DTEK's pages it takes the schedule (`DisconSchedule.fact`) and the text of the banner and checks them strictly. The format is described in [`DtekFileParser`](https://github.com/andriykohut/outages/blob/main/core/src/main/kotlin/party/orlyk/outages/core/source/dtek/DtekFileParser.kt).
- A page that passes replaces the region's file in one step. After an error, or if nothing has changed, the old file stays, with the old time in `readAt`, so a reader can see how old it is.
- DTEK's sites sometimes answer with the page of their bot check (Imperva). The log then says `refused by the bot check`, and the next read usually works. `DisconSchedule.fact assignment not found` points to a page that has really changed.
- During emergency shutdowns DTEK can take the schedule off the page and leave only a banner about them. The file then has the banner and `null` for the schedule.
- It serves only these files and `/healthz`. `/healthz` says that the process runs, not that the files are fresh.

Each region has a list of ways to load its page, which are tried in order:

| Strategy | What it uses |
|---|---|
| `http` | A plain request |
| `lightpanda` | [Lightpanda](https://github.com/lightpanda-io/browser), a small headless browser |
| `chrome` | Any Chrome with an open DevTools port |
| `off` | Nothing: the region is not read |

### Zhytomyr oblast

The site of Zhytomyroblenergo gives some programs a table with other hours, which has the right day and form. So one reading does not show whether its hours are right:

- A browser (`lightpanda` or `chrome`) reads the page about every five minutes.
- When it says something new, a plain request with its own fixed User-Agent reads it too. The file is written only if both say the same. Otherwise the old file stays, as after any error, and the log has both tables.
- This does not help if both get the same wrong table. Compare the file with the page in your own browser now and then.

The site's `robots.txt` asks programs not to read this page, and the site answers only some networks, many data centres not among them. That is why the region is off unless you set `ZHYTOMYR_STRATEGIES`. `ZHYTOMYR_URL` can lead to the site through a network that it answers.

The file is described in [`ZhytomyrFileParser`](https://github.com/andriykohut/outages/tree/main/core/src/main/kotlin/party/orlyk/outages/core/source/zhytomyr).

## Run it

```sh
docker compose up -d --build
curl http://127.0.0.1:8790/odesa.json
```

This starts the fetcher and Lightpanda. The files are served on 127.0.0.1 only.

To read each page once and stop:

```sh
docker compose run --rm outages-fetcher --once
```

To check a page that you saved from a browser, without any network:

```sh
go run ./cmd/outages-fetcher --parse-file saved.html
# For a page of another day, give the time when it was saved:
go run ./cmd/outages-fetcher --parse-file saved.html --read-at 2026-12-26T07:20:03Z
```

## Settings

Copy `.env.example` to `.env` to change them.

| Variable | Default | Meaning |
|---|---|---|
| `ODESA_STRATEGIES` | `http,lightpanda` | How to load the page of Odesa oblast |
| `KYIV_REGION_STRATEGIES` | `lightpanda` | How to load the page of Kyiv oblast |
| `ZHYTOMYR_STRATEGIES` | `off` | How to load the page of Zhytomyr oblast: `lightpanda`, `chrome` or both |
| `ZHYTOMYR_URL` | the page above | Address of the page of Zhytomyr oblast |
| `POLL_INTERVAL` | `5m` | Time between two reads, give or take a fifth |
| `FETCH_TIMEOUT` | `60s` | Limit for one region, over all its strategies |
| `CDP_SETTLE_TIMEOUT` | `5s` | How long a browser waits for the schedule after the page has loaded |
| `LIGHTPANDA_CDP_URL` | `ws://lightpanda:9222` | Address of Lightpanda |
| `CHROME_CDP_URL` | `http://chrome:9222` | Address of Chrome |
| `USER_AGENT` | `outages-fetcher/0.1` | Sent by `http` |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |

## Use it with the outages server

Set `DTEK_FILES_URL` of the server to the address of this program, for example `http://127.0.0.1:8790`, and `ZHYTOMYR_FILE_URL` to that of its file, for example `http://127.0.0.1:8790/zhytomyr.json`. The server ignores files that are older than 20 minutes. `ops/prometheus-alerts.yml` has an alert for that, for DTEK's two regions.

## Development

```sh
go test -race ./...
```
