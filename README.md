# IP Query Documentation

A Go-based service for querying geographic location information by IP address, with cross-validation between two independent IP geolocation databases.

## Database Requirements

Database files are not included in the repository. Download both databases and place them in the working directory (or pass custom paths via flags):

1. **IP2LOCATION-LITE-DB11.BIN** (IPv4 only) from [lite.ip2location.com](https://lite.ip2location.com/database-download)
2. **dbip-city-lite.mmdb** (IPv4 + IPv6) from [db-ip.com/db/download/ip-to-city-lite](https://db-ip.com/db/download/ip-to-city-lite)

Either database can be disabled by passing an empty path (e.g. `-mmdb_path=""`), but at least one must be configured. Full cross-validation requires both.

## Features

- Simple REST API endpoint and CLI query mode
- **Cross-validation** between IP2Location and DB-IP City Lite: compares ISO country code, region and city, and reports agreement/confidence plus per-source details
- DB-IP is used as the primary source by default (configurable with `-primary`); if the primary source has no data, the service automatically falls back to the other source
- **Country-code conflict resolution**: when the two databases disagree on the country, IP2Location always wins regardless of `-primary`; in all other cases DB-IP is preferred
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
ipquery -port :80 -db_path ./IP2LOCATION-LITE-DB11.BIN -mmdb_path ./dbip-city-lite.mmdb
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

| Flag | Default | Description |
| --- | --- | --- |
| `-db_path` | `./IP2LOCATION-LITE-DB11.BIN` | IP2Location BIN path; empty disables this source |
| `-mmdb_path` | `./dbip-city-lite.mmdb` | DB-IP City Lite MMDB path; empty disables this source |
| `-primary` | `dbip` | Primary source (`dbip` or `ip2location`) used when countries agree; ignored on country-code conflicts, where IP2Location always wins |
| `-include_sources` | `true` | Include per-source details in `sources` |
| `-port` | `:8080` | HTTP listen address |
| `-api_key` | `$IPQUERY_API_KEY` | Enables request signature verification |
| `-locale` | `zh-CN` | Localization file base name (`<locale>.json`) |
| `-query` | `""` | Query comma-separated IPs directly and exit |

### Response Format

The service returns location data in JSON format:

```json
{
  "ip": "114.114.114.114",
  "country": "中国",
  "country_code": "CN",
  "province": "山东省",
  "city": "济南",
  "code": "0",
  "verified": false,
  "confidence": "medium",
  "source": "dbip",
  "discrepancies": ["province", "city"],
  "sources": {
    "ip2location": {
      "country": "中国",
      "country_code": "CN",
      "province": "江苏省",
      "city": "南京"
    },
    "dbip": {
      "country": "中国",
      "country_code": "CN",
      "province": "山东省",
      "city": "济南"
    }
  }
}
```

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
  - `low` — country codes differ; IP2Location is always used as the returned location
  - `unverified` — only one source has data (e.g. IPv6 with an IPv4-only IP2Location database)
- `source`: Which source supplied the returned location (`dbip` or `ip2location`)
- `discrepancies`: Fields that differ between sources, from `country_code`, `province`, `city` (omitted when empty)
- `sources`: Per-source localized results for auditing (omitted when `-include_sources=false` or a source has no data)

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
  {"ip":"34.32.23.12","country":"德国","country_code":"DE","province":"State of Berlin","city":"柏林","code":"0","verified":false,"confidence":"medium","source":"dbip","discrepancies":["province"],"sources":{"ip2location":{"country":"德国","country_code":"DE","province":"柏林","city":"柏林"},"dbip":{"country":"德国","country_code":"DE","province":"State of Berlin","city":"柏林"}}}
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
  javyliu/ipquery:v1.0.1
```

To specify an `IPQUERY_API_KEY` environment variable:

```bash
podman run --rm -it -p 8080:8080 \
  -v ./IP2LOCATION-LITE-DB11.BIN:/app/IP2LOCATION-LITE-DB11.BIN \
  -v ./dbip-city-lite.mmdb:/app/dbip-city-lite.mmdb \
  -e IPQUERY_API_KEY=xxxx \
  javyliu/ipquery:v1.0.1
```

## Localization

You can specify the `-locale` option at startup; the default is `zh-CN`.

```bash
ipquery -locale=zh-CN
```

The corresponding localization file is `zh-CN.json`:
```json
{
  "countries": { "US": "美国", "CN": "中国" },
  "regions": { "CA": "加利福尼亚", "BJ": "北京" },
  "cities": { "Los Angeles": "洛杉矶", "Beijing": "北京" }
}
```

## License

IpQuery is released under the MIT License.
