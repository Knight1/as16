# as16

Watches the RIPE NCC region for free 16-bit AS numbers and records when they
are freed, reassigned or transferred, from whom and to whom.

## Run

    docker compose up --build -d
    docker compose logs -f

Files are written to `./data`. The container runs as uid 1000, so on Linux
create `./data` first with that owner.

Without Docker: `go run . -data ./data`. Add `-once` for a single check, for
example from a scheduled CI job.

## Output

- `free.json`   - AS numbers without a holder. `available` can be assigned,
  `reserved` was returned but is not assignable yet.
- `events.json` - history, oldest first, with `from`, `to` and `date`.
- `state.json`  - last known state. Keep it: without it changes are not seen.
- `cache/`      - downloaded source files, safe to delete.

| Event | Meaning |
| --- | --- |
| `freed` | returned by its holder |
| `available` / `withdrawn` | became assignable / no longer assignable |
| `reassigned` | given out again, previous holder known |
| `assigned` | given out, previous holder not known |
| `transferred` | listed in the RIPE NCC transfer log (since 2015) |
| `holder_changed` | new organisation without a logged transfer |
| `org_changed` | same holder, moved to another of its organisation records |
| `entered_region` / `left_region` | added to / removed from the RIPE NCC list |

The first run only sets the baseline and imports the transfer log. Previous
holders are therefore known only for numbers freed after that. Dates have a
resolution of one day, because the sources are published daily.

## Development

`./check.sh` runs go fmt, go vet, go test and govulncheck, and fails if test
coverage is below 100%. CI runs the same script and builds the Docker image.

## Sources

All from ftp.ripe.net: the delegated-extended statistics, the transfer log and
the aut-num and organisation dumps of the RIPE Database.
