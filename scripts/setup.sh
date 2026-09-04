#!/bin/bash

echo "Setting up Go modules..."
go mod tidy

echo ""
echo "Building executables..."
go build -o generate_csvs generate_csvs.go
go build -o test_mongo_connection test_mongo_connection.go
go build -o populate_csvs populate_csvs.go
go build -o append_ppsn_data append_ppsn_data.go
go build -o generate_latest_site_data generate_latest_site_data.go
go build -o fetch_data_dicts fetch_data_dicts.go
go build -o cycle_pipeline cycle_pipeline.go
go build -o update_subject_index update_subject_index.go
go build -o split_qa_by_site split_qa_by_site.go

echo ""
echo "Setup complete!"
echo ""
echo "Available commands:"
echo "  ./run_cycle.sh            - Run full cycle pipeline (recommended)"
echo "  ./cycle_pipeline          - Run cycle pipeline directly (Go binary)"
echo "  ./update_subject_index    - Build or merge the subject registry from cycle CSVs"
echo "  ./split_qa_by_site        - Split a QA error CSV into per-site files"
echo "  ./generate_csvs           - Generate CSV files with headers from API"
echo "  ./test_mongo_connection   - Test MongoDB connection"
echo "  ./populate_csvs           - Populate CSVs with data from MongoDB"
echo "  ./append_ppsn_data        - Append PPSN data from different database"
echo "  ./generate_latest_site_data - Build aggregated site CSVs from MongoDB only"
echo "  ./fetch_data_dicts        - Fetch data dictionaries from NDA API"

