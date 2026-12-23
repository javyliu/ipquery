# IP Query Documentation

A Go-based service for querying geographic location information by IP address, with cross-validation between two independent IP geolocation databases.

## Database Requirements

Database files are not included in the repository. Download both databases and place them in the working directory (or pass custom paths via flags):

1. **IP2LOCATION-LITE-DB11.BIN** (IPv4 only) from [lite.ip2location.com](https://lite.ip2location.com/database-download)
2. **dbip-city-lite.mmdb** (IPv4 + IPv6) from [db-ip.com/db/download/ip-to-city-lite](https://db-ip.com/db/download/ip-to-city-lite)

Either database can be disabled by passing an empty path (e.g. `-mmdb_path=""`), but at least one must be configured. Full cross-validation requires both.

## Features

- Simple REST API endpoint and CLI query mode
- **Cross-validation** between IP2Location and DB-IP City Lite: compares ISO country code, region and city, and reports agreement/confidence
- **Online verification & local cache**: when the two databases disagree on country or province, the service queries `ipwho.is` and stores the verified result in a local SQLite database (`ipquery_whois.db`, WAL mode), loaded into an in-memory cache at startup. Every query checks the cache first; on a hit it returns immediately with `source: "cache"` without touching either local database or the network. `source` is `ipwho` for a live verification and `cache` for a cached one. Requests time out after `-whois_timeout` (default `3s`); on timeout or any verification error, the service falls back to the `-primary` source (default `dbip`) and sets `source` to the actual source used (`dbip` or `ip2location`)
- DB-IP is used as the primary source by default (configurable with `-primary`); if the primary source has no data, the service automatically falls back to the other source
- IPv6 support through DB-IP (IPv4-only IP2Location lookups are skipped for IPv6 instead of returning corrupted records)
- Localization via `zh-CN.json`

## Installation for Development

1. Clone the repository:
   ```bash
   git clone <repository-url>
   cd ipquery
   ```

2. Install dependencies:
   ```bash
   go mod tidy
   ```

3. Run the service:
   ```bash
   go run .
   ```

The service will start running on `http://localhost:8080`.

## Usage

There are two ways to use the service:

### API Service Mode

Query location information by making a GET request to the `/query` endpoint.
- If no `api_key` is specified, the API request only requires the IP address.
- If an `api_key` environment variable is set, the API request must include a `sign` (signature) and `time` (timestamp) in addition to the IP address.
- Alternatively, set the environment variable `IPQUERY_API_KEY=xxxx`.

Start the service with both databases:

```bash
ipquery -port :80 -db_path ./IP2LOCATION-LITE-DB11.BIN -mmdb_path ./dbip-city-lite.mmdb -locale ./zh-CN.json
```

Or with an API key and IP2Location as the primary source:

```bash
ipquery -api_key=xxx -port :80 -primary=ip2location
```

Make API requests:

```bash
curl "http://localhost:8080/query?ip=202.106.0.20"
curl "http://localhost:8080/query?ip=202.106.0.20&sign=xxx&time=2020303434"
```

### Command-Line Mode

```bash
ipquery -query 202.106.0.20,8.8.8.8
```

### Startup Flags

| Flag             | Default                       | Description                                                                                                                                               |
| ---------------- | ----------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `-db_path`       | `./IP2LOCATION-LITE-DB11.BIN` | IP2Location BIN path; empty disables this source                                                                                                          |
| `-mmdb_path`     | `./dbip-city-lite.mmdb`       | DB-IP City Lite MMDB path; empty disables this source                                                                                                     |
| `-primary`       | `dbip`                        | Primary source (`dbip` or `ip2location`), prioritized on `ipwho.is` errors; when remote verification is disabled, IP2Location wins country-code conflicts |
| `-verify_remote` | `true`                        | Query `ipwho.is` when country or province disagrees; on error falls back to `-primary`                                                                    |
| `-whois_cache`   | `./ipquery_whois.db`          | Local SQLite cache path for verified results; empty disables caching                                                                                      |
| `-whois_timeout` | `3s`                          | Timeout for a single `ipwho.is` request (Go duration, e.g. `3s`, `500ms`)                                                                                 |
| `-port`          | `:8080`                       | HTTP listen address                                                                                                                                       |
| `-api_key`       | `$IPQUERY_API_KEY`            | Enables request signature verification                                                                                                                    |
| `-locale`        | `./zh-CN.json`                | Localization JSON file path; the filename stem (e.g. `zh-CN`) is also used as the MMDB language tag                                                      |
| `-query`         | `""`                          | Query comma-separated IPs directly and exit                                                                                                               |

### Response Format

The service returns location data in JSON format:

```json
{
  "ip": "119.29.29.29",
  "country": "中国",
  "country_code": "CN",
  "province": "广东省",
  "city": "广州",
  "code": "0",
  "verified": false,
  "confidence": "low",
  "source": "ipwho",
  "discrepancies": ["country_code", "province", "city"]
}
```

### Verification Cache

Verified results are stored in `-whois_cache` (default `./ipquery_whois.db`, SQLite with WAL), and adopted on subsequent queries for the same IP with `source: "cache"`. The cache is loaded into memory at startup; cache hits are O(1) and never hit the local databases or `ipwho.is`. Writes are incremental `UPSERT`s, so multiple processes can safely share the same file.

```sql
CREATE TABLE verification_cache (
    ip TEXT PRIMARY KEY,
    country TEXT NOT NULL,
    country_code TEXT NOT NULL,
    province TEXT NOT NULL,
    city TEXT NOT NULL,
    verified INTEGER NOT NULL,
    confidence TEXT NOT NULL,
    discrepancies TEXT NOT NULL DEFAULT '',
    verified_at TEXT NOT NULL
);
```

Inspect or delete entries with `sqlite3`:

```bash
sqlite3 ./ipquery_whois.db "SELECT ip, country_code, province, city, verified_at FROM verification_cache;"
sqlite3 ./ipquery_whois.db "DELETE FROM verification_cache WHERE ip='119.29.29.29';"
```

To force re-verification of an IP, delete its row or remove the cache file (or pass `-whois_cache=""` to run without persistence).

### Response Fields

Core fields (backward compatible with previous versions):

- `ip`: The queried IP address
- `country`: Country name (localized)
- `country_code`: Two-letter country code (ISO 3166-1 alpha-2)
- `province`: Region or province name (localized)
- `city`: City name (localized)
- `code`: Status code, `"0"` on success
- `error`: Present only when the query fails

Cross-validation fields:

- `verified`: `true` only when both databases agree on country code, region and city (`confidence == "high"`)
- `confidence`:
  - `high` — both sources agree on country, region and city
  - `medium` — country code agrees, but region and/or city differs
  - `low` — country codes differ; online verification is attempted (see below), otherwise `-primary` is used on errors (IP2Location when remote verification is disabled)
  - `unverified` — only one source has data (e.g. IPv6 with an IPv4-only IP2Location database)
- `source`: Which source supplied the returned location:
  - `dbip` / `ip2location` — local database (no online verification needed or verification failed)
  - `ipwho` — live `ipwho.is` verification result
  - `cache` — previously verified result from the local SQLite cache
- `discrepancies`: Fields that differ between local databases, from `country_code`, `province`, `city` (omitted when empty)

## API Endpoint

**GET** `/query?ip=<ip_address>`

- **Parameters**:
  - `ip` (required): IP address to query (IPv4 or IPv6). Multiple IPs can be separated by commas, returning an array of location objects.

- **Response**: A JSON object for a single IP, or an array of location objects for multiple IPs.

**Examples**:

- Single IP request:
  ```
  /query?ip=34.32.23.12
  ```
  ```json
  {"ip":"34.32.23.12","country":"德国","country_code":"DE","province":"State of Berlin","city":"柏林","code":"0","verified":false,"confidence":"medium","source":"dbip","discrepancies":["province"]}
  ```

- Multiple IP request:
  ```
  /query?ip=34.32.23.12,34.32.23.13
  ```
  Returns a JSON array with one object per IP.

## Development

To build and test the application:

```bash
go build -o ipquery
go test ./...
```

## Using Docker or Podman

Mount both database files into the container:

```bash
podman run --rm -it -p 8080:8080 \
  -v ./IP2LOCATION-LITE-DB11.BIN:/app/IP2LOCATION-LITE-DB11.BIN \
  -v ./dbip-city-lite.mmdb:/app/dbip-city-lite.mmdb \
  javyliu/ipquery:v1.0.8
```

To specify an `IPQUERY_API_KEY` environment variable:

```bash
podman run --rm -it -p 8080:8080 \
  -v ./IP2LOCATION-LITE-DB11.BIN:/app/IP2LOCATION-LITE-DB11.BIN \
  -v ./dbip-city-lite.mmdb:/app/dbip-city-lite.mmdb \
  -v ./zh-CN.json:/app/zh-CN.json \
  -v ./ipquery_whois.db:/app/ipquery_whois.db \
  -e IPQUERY_API_KEY=xxxx \
  javyliu/ipquery:v1.0.8
```

## Localization

`-locale` takes the path to a localization JSON file; the default is `./zh-CN.json`. Its filename stem (without directory and `.json` extension) is also used as the language tag for DB-IP MMDB country names, e.g. `zh-CN.json` -> `zh-CN`.

```bash
ipquery -locale=./zh-CN.json
```

The localization file format is:
```json
{
  "countries": { "US": "美国", "CN": "中国" },
  "regions": { "CA": "加利福尼亚", "BJ": "北京" },
  "cities": { "Los Angeles": "洛杉矶", "Beijing": "北京" }
}
```

## License

IpQuery is released under the MIT License.
