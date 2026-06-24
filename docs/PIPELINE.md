# Cycle Data Pipeline

Unified pipeline for generating per-cycle site-combined data CSVs, data dictionaries, patient statistics, and optional S3 upload.

## Prerequisites

- Go 1.18 or higher
- MongoDB running locally (default: `mongodb://localhost:27017`)
- AWS CLI configured (only required for S3 upload)
- Network access to NDA API: `https://nda.nih.gov/api/datadictionary/datastructure`

## One-Time Setup

```bash
chmod +x setup.sh run_cycle.sh
./setup.sh
```

## Running a New Cycle

```bash
./run_cycle.sh --cycle 3 --month jul --year 2026
```

Or run the Go binary directly (skips S3 prompt):

```bash
./cycle_pipeline --cycle 3 --month jul --year 2026
```

### What Happens

1. **Infrastructure** — Creates `cycle3_jul2026/` with `data/`, `data_dicts/`, and `stats/` subdirectories, plus the shared master `data_dicts/` at repo root if it does not exist.

2. **Database selection** — Lists MongoDB databases matching `*-data` and prompts you to pick one (e.g. `2026-JUL-data`). Pass `--db 2026-JUL-data` to skip the prompt.

3. **Data gathering** — For each collection in the chosen database:
   - Discovers columns from document fields (excluding internal fields)
   - Writes combined site CSVs to `cycle3_jul2026/data/`
   - Adds a `site` column using `site_mappings.csv`
   - Accumulates patient counts by `subjectkey`

4. **Patient stats** — Writes three CSV files to `cycle3_jul2026/stats/`:
   - `cycle_summary.csv` — cycle totals
   - `patients_per_structure.csv` — unique patients per data structure
   - `patients_per_structure_per_site.csv` — unique patients per structure per site

5. **Data dictionaries** — For each data structure CSV:
   - Copies from shared master `data_dicts/` if already cached
   - Otherwise fetches from NDA API and saves to both shared master and cycle `data_dicts/`

6. **Summary** — Prints counts of CSVs created, skipped, errors, and patient totals.

7. **S3 upload (optional)** — `run_cycle.sh` prompts to sync the cycle directory to S3.

## Directory Layout

```
cycle3_jul2026/
├── data/                  # one CSV per data structure (combined site data)
│   ├── aces01.csv
│   └── ...
├── data_dicts/            # dictionary CSVs for this cycle
│   ├── aces01_dict.csv
│   └── ...
└── stats/                 # patient/structure counts
    ├── cycle_summary.csv
    ├── patients_per_structure.csv
    └── patients_per_structure_per_site.csv

data_dicts/                # shared master dictionary cache (repo root, not uploaded alone)
├── aces01_dict.csv
└── ...
```

## Site Mapping

Sites are resolved from [`site_mappings.csv`](site_mappings.csv) using the document's `net_id` field.

**JASPer / SPARC-XP:** Both sites share `net_id` `pv328`. When a duplicate is detected:
- `src_subject_id` starting with `SPARC` (case-insensitive) → **SPARC-XP**
- Otherwise → **JASPer**

**PPSN:** Uses standard `net_id` mapping from the selected cycle database (no separate database).

## Ignored Mongo Fields

These fields are excluded from CSV headers and row output:

| Field | Reason |
|-------|--------|
| `_id` | MongoDB document ID |
| `_portal_submission_id` | Internal portal metadata |
| `net_id` | Used for site resolution only |
| `_portal_dataset_id` | Internal portal metadata |
| `row_index` | Internal row index |

## Patient Stats

Stats are computed during data gathering (single Mongo pass):

- **Total unique patients** — unique `subjectkey` values across all structures (each patient counted once cycle-wide)
- **Per structure** — unique `subjectkey` within each structure (multiple timepoints count as one)
- **Per structure per site** — unique `subjectkey` for each structure + site combination
- Rows with empty `subjectkey` are excluded from counts

## CLI Reference

### Required flags

| Flag | Description |
|------|-------------|
| `--cycle N` | Cycle number (e.g. `3`) |
| `--month jan\|jul` | Half-year month token |
| `--year YYYY` | Four-digit year |

### Optional flags

| Flag | Description |
|------|-------------|
| `--db NAME` | MongoDB database name (skip interactive picker) |
| `--mongo-uri URI` | MongoDB URI (default: `mongodb://localhost:27017`) |
| `--mappings FILE` | Site mappings CSV (default: `site_mappings.csv`) |
| `--base-dir DIR` | Output base directory (default: `.`) |
| `--force-dicts` | Re-fetch dictionaries even if in shared cache |
| `--skip-dicts` | Skip dictionary fetch phase |
| `--yes-s3` | Upload to S3 without prompting (`run_cycle.sh` only) |

### Environment variables

| Variable | Description |
|----------|-------------|
| `S3_BUCKET` | S3 bucket (default: `spinup-003034-impact-mh-data`) |
| `AWS_PROFILE` | AWS CLI profile (optional) |

## Manual S3 Sync

If you skip the S3 prompt during the pipeline, or want to upload later:

### 1. Verify AWS credentials

```bash
aws sts get-caller-identity
```

### 2. Set variables

```bash
CYCLE_DIR=cycle3_jul2026
S3_BUCKET=spinup-003034-impact-mh-data
```

### 3. Sync the full cycle directory

```bash
aws s3 sync "${CYCLE_DIR}/" "s3://${S3_BUCKET}/${CYCLE_DIR}/" \
  --exclude ".DS_Store" --exclude "*.tmp"
```

This uploads `data/`, `data_dicts/`, and `stats/`.

### 4. Sync individual subdirectories (optional)

```bash
aws s3 sync "${CYCLE_DIR}/data/" "s3://${S3_BUCKET}/${CYCLE_DIR}/data/"
aws s3 sync "${CYCLE_DIR}/data_dicts/" "s3://${S3_BUCKET}/${CYCLE_DIR}/data_dicts/"
aws s3 sync "${CYCLE_DIR}/stats/" "s3://${S3_BUCKET}/${CYCLE_DIR}/stats/"
```

### 5. Preview without uploading

Add `--dryrun` to any sync command:

```bash
aws s3 sync "${CYCLE_DIR}/" "s3://${S3_BUCKET}/${CYCLE_DIR}/" --dryrun
```

### 6. Verify upload

```bash
aws s3 ls "s3://${S3_BUCKET}/${CYCLE_DIR}/" --recursive --human-readable --summarize
```

## Idempotent Reruns

Re-running the same cycle command is safe:

- Directories are reused if they already exist
- Data CSVs are regenerated from MongoDB (overwritten)
- Stats CSVs are overwritten
- Dictionaries are copied from shared cache unless `--force-dicts` is passed
- S3 sync only uploads changed files

## Troubleshooting

### MongoDB connection failed

- Confirm MongoDB is running: `docker ps | grep mongo`
- Test connectivity: `./test_mongo_connection`
- Use `--mongo-uri` if MongoDB is on a non-default port

### Unknown net_id warnings

A document's `net_id` is not in `site_mappings.csv`. The row is still written with an empty `site` column. Update `site_mappings.csv` if a new site was added.

### NDA API 404 for a dictionary

The data structure name may not exist in the NDA dictionary. The pipeline continues with other structures; check the summary for error counts.

### JASPer data labeled as SPARC-XP (or vice versa)

Verify `src_subject_id` values: SPARC-XP subjects should have IDs starting with `SPARC`.

## Legacy Workflow

The older multi-script workflow (`generate_csvs`, `populate_csvs`, `append_ppsn_data`) is still available. See [README.md](README.md) for details.
