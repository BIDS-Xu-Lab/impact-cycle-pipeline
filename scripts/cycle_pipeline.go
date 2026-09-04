package main

import (
	"bufio"
	"context"
	"encoding/csv"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"data_scripts/internal/subjectregistry"
)

const (
	defaultMongoURI  = "mongodb://localhost:27017"
	defaultMappings  = "site_mappings.csv"
	defaultBaseDir   = "."
	ndaAPIBaseURL    = "https://nda.nih.gov/api/datadictionary/datastructure"
	unknownSiteLabel = "(unknown)"
)

var ignoredFields = map[string]bool{
	"_id":                   true,
	"_portal_submission_id": true,
	"net_id":                true,
	"_portal_dataset_id":    true,
	"row_index":             true,
}

type SiteMapping struct {
	Project string
	NetID   string
}

type patientStats struct {
	globalSubjectKeys        map[string]bool
	structureSubjectKeys     map[string]map[string]bool
	structureSiteSubjectKeys map[string]map[string]map[string]bool
	emptySubjectKeyRows      int
}

func newPatientStats() *patientStats {
	return &patientStats{
		globalSubjectKeys:        make(map[string]bool),
		structureSubjectKeys:     make(map[string]map[string]bool),
		structureSiteSubjectKeys: make(map[string]map[string]map[string]bool),
	}
}

func (s *patientStats) record(structure, site, subjectKey string) {
	if subjectKey == "" {
		s.emptySubjectKeyRows++
		return
	}

	s.globalSubjectKeys[subjectKey] = true

	if s.structureSubjectKeys[structure] == nil {
		s.structureSubjectKeys[structure] = make(map[string]bool)
	}
	s.structureSubjectKeys[structure][subjectKey] = true

	siteKey := site
	if siteKey == "" {
		siteKey = unknownSiteLabel
	}
	if s.structureSiteSubjectKeys[structure] == nil {
		s.structureSiteSubjectKeys[structure] = make(map[string]map[string]bool)
	}
	if s.structureSiteSubjectKeys[structure][siteKey] == nil {
		s.structureSiteSubjectKeys[structure][siteKey] = make(map[string]bool)
	}
	s.structureSiteSubjectKeys[structure][siteKey][subjectKey] = true
}

type pipelineConfig struct {
	cycle            int
	month            string
	year             int
	mongoURI         string
	mappings         string
	baseDir          string
	dbName           string
	forceDicts       bool
	skipDicts        bool
	registry         string
	previousRegistry string
	skipRegistry     bool
}

type pipelineResult struct {
	cycleDir            string
	mongoDatabase       string
	csvCreated          int
	csvSkipped          int
	csvErrors           int
	siteWarnings        int
	dictsFetched        int
	dictsCopied         int
	dictErrors          int
	stats               *patientStats
	registryPath        string
	rootRegistryPath    string
	registryPatients    int
	registrySites       int
	registryAdded       int
	registryEnrollments int
	registryMultiSite   int
}

func main() {
	cfg, err := parseFlags()
	if err != nil {
		log.Fatal(err)
	}

	cycleDirName := fmt.Sprintf("cycle%d_%s%d", cfg.cycle, cfg.month, cfg.year)
	cycleDir := filepath.Join(cfg.baseDir, cycleDirName)
	sharedDictsDir := filepath.Join(cfg.baseDir, "data_dicts")
	dataDir := filepath.Join(cycleDir, "data")
	cycleDictsDir := filepath.Join(cycleDir, "data_dicts")
	statsDir := filepath.Join(cycleDir, "stats")
	subjectsDir := filepath.Join(cycleDir, "subjects")

	fmt.Println("Cycle Data Pipeline")
	fmt.Println(strings.Repeat("=", 60))
	fmt.Printf("Cycle directory: %s\n\n", cycleDir)

	fmt.Println("Phase 1: Creating infrastructure...")
	for _, dir := range []string{dataDir, cycleDictsDir, statsDir, subjectsDir, sharedDictsDir} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			log.Fatalf("Failed to create directory %s: %v", dir, err)
		}
	}
	fmt.Println("  Directories ready.")

	mappings, netIDToSites, err := loadSiteMappings(cfg.mappings)
	if err != nil {
		log.Fatalf("Failed to read site mappings: %v", err)
	}
	fmt.Printf("  Loaded %d site mappings from %s\n", len(mappings), cfg.mappings)

	connectCtx, connectCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer connectCancel()

	client, err := mongo.Connect(connectCtx, options.Client().ApplyURI(cfg.mongoURI))
	if err != nil {
		log.Fatalf("Failed to connect to MongoDB: %v", err)
	}
	defer func() {
		if err := client.Disconnect(context.Background()); err != nil {
			log.Printf("Error disconnecting: %v", err)
		}
	}()

	if err := client.Ping(connectCtx, nil); err != nil {
		log.Fatalf("Failed to ping MongoDB: %v", err)
	}

	dbName := cfg.dbName
	if dbName == "" {
		dbName, err = pickDatabase(connectCtx, client)
		if err != nil {
			log.Fatalf("Failed to select database: %v", err)
		}
	}

	fmt.Printf("\nPhase 2: Gathering data from MongoDB database %q...\n", dbName)

	dbCtx, dbCancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer dbCancel()

	database := client.Database(dbName)
	stats := newPatientStats()

	result := &pipelineResult{
		cycleDir:      cycleDir,
		mongoDatabase: dbName,
		stats:         stats,
	}

	collections, err := listCollections(dbCtx, database)
	if err != nil {
		log.Fatalf("Failed to list collections: %v", err)
	}
	fmt.Printf("  Found %d collections\n\n", len(collections))

	for _, collectionName := range collections {
		fmt.Printf("Processing: %s\n", collectionName)

		headers, docCount, err := discoverHeaders(dbCtx, database, collectionName)
		if err != nil {
			fmt.Printf("  Error discovering headers: %v\n", err)
			result.csvErrors++
			continue
		}

		if docCount == 0 {
			fmt.Printf("  No documents found, skipping\n")
			result.csvSkipped++
			continue
		}

		csvPath := filepath.Join(dataDir, collectionName+".csv")
		rows, warnings, err := writeCollectionCSV(
			dbCtx, database, collectionName, mappings, netIDToSites,
			headers, csvPath, stats,
		)
		if err != nil {
			fmt.Printf("  Error writing CSV: %v\n", err)
			if _, statErr := os.Stat(csvPath); statErr == nil {
				os.Remove(csvPath)
			}
			result.csvErrors++
			continue
		}

		result.siteWarnings += warnings
		fmt.Printf("  Created %s (%d columns, %d rows)\n", csvPath, len(headers), rows)
		result.csvCreated++
	}

	if err := writeStatsCSV(statsDir, cycleDirName, dbName, stats); err != nil {
		log.Fatalf("Failed to write stats CSVs: %v", err)
	}
	fmt.Printf("\n  Stats written to %s/\n", statsDir)

	if !cfg.skipRegistry {
		fmt.Println("\nUpdating subject registry...")
		cycleRegistryPath := filepath.Join(subjectsDir, "subject_registry.json")
		if err := updateSubjectRegistry(cfg, dataDir, cycleRegistryPath, result); err != nil {
			log.Fatalf("Failed to update subject registry: %v", err)
		}
		fmt.Printf("  Registry written to %s\n", cycleRegistryPath)
		if result.rootRegistryPath != "" && result.rootRegistryPath != cycleRegistryPath {
			fmt.Printf("  Canonical copy: %s\n", result.rootRegistryPath)
		}
	} else {
		fmt.Println("\nSubject registry: skipped (--skip-registry)")
	}

	if !cfg.skipDicts {
		fmt.Println("\nPhase 3: Fetching data dictionaries...")
		fetched, copied, dictErrors := fetchDictionaries(dataDir, sharedDictsDir, cycleDictsDir, cfg.forceDicts)
		result.dictsFetched = fetched
		result.dictsCopied = copied
		result.dictErrors = dictErrors
	} else {
		fmt.Println("\nPhase 3: Skipped (--skip-dicts)")
	}

	printSummary(result)

	if result.csvErrors > 0 || result.dictErrors > 0 {
		os.Exit(1)
	}
}

func parseFlags() (*pipelineConfig, error) {
	cfg := &pipelineConfig{}

	flag.IntVar(&cfg.cycle, "cycle", 0, "Cycle number (required, e.g. 3)")
	flag.StringVar(&cfg.month, "month", "", "Half-year month token: jan or jul (required)")
	flag.IntVar(&cfg.year, "year", 0, "Four-digit year (required, e.g. 2026)")
	flag.StringVar(&cfg.mongoURI, "mongo-uri", defaultMongoURI, "MongoDB connection URI")
	flag.StringVar(&cfg.mappings, "mappings", defaultMappings, "Path to site_mappings.csv")
	flag.StringVar(&cfg.baseDir, "base-dir", defaultBaseDir, "Base directory for cycle output")
	flag.StringVar(&cfg.dbName, "db", "", "MongoDB database name (skip interactive picker)")
	flag.BoolVar(&cfg.forceDicts, "force-dicts", false, "Re-fetch dictionaries even if in shared store")
	flag.BoolVar(&cfg.skipDicts, "skip-dicts", false, "Skip dictionary fetch phase")
	flag.StringVar(&cfg.registry, "registry", "subject_registry.json", "Canonical subject registry JSON path")
	flag.StringVar(&cfg.previousRegistry, "previous-registry", "", "Existing registry to merge into (default: --registry if it exists)")
	flag.BoolVar(&cfg.skipRegistry, "skip-registry", false, "Skip subject registry generation")

	flag.Parse()

	if cfg.cycle <= 0 {
		return nil, fmt.Errorf("--cycle is required and must be positive")
	}
	cfg.month = strings.ToLower(strings.TrimSpace(cfg.month))
	if cfg.month != "jan" && cfg.month != "jul" {
		return nil, fmt.Errorf("--month must be jan or jul")
	}
	if cfg.year < 2000 || cfg.year > 2100 {
		return nil, fmt.Errorf("--year is required and must be a valid four-digit year")
	}

	return cfg, nil
}

func loadSiteMappings(filename string) ([]SiteMapping, map[string][]string, error) {
	file, err := os.Open(filename)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()

	reader := csv.NewReader(file)
	records, err := reader.ReadAll()
	if err != nil {
		return nil, nil, err
	}

	if len(records) < 2 {
		return nil, nil, fmt.Errorf("site mappings file must have at least a header and one record")
	}

	var mappings []SiteMapping
	netIDToSites := make(map[string][]string)

	for i := 1; i < len(records); i++ {
		if len(records[i]) < 2 {
			continue
		}
		m := SiteMapping{
			Project: strings.TrimSpace(records[i][0]),
			NetID:   strings.TrimSpace(records[i][1]),
		}
		mappings = append(mappings, m)
		netIDToSites[m.NetID] = append(netIDToSites[m.NetID], m.Project)
	}

	return mappings, netIDToSites, nil
}

func pickDatabase(ctx context.Context, client *mongo.Client) (string, error) {
	databases, err := client.ListDatabaseNames(ctx, bson.M{})
	if err != nil {
		return "", fmt.Errorf("failed to list databases: %w", err)
	}

	var dataDBs []string
	for _, name := range databases {
		if strings.HasSuffix(name, "-data") {
			dataDBs = append(dataDBs, name)
		}
	}
	sort.Strings(dataDBs)

	reader := bufio.NewReader(os.Stdin)

	fmt.Println("\nAvailable *-data databases:")
	if len(dataDBs) == 0 {
		fmt.Println("  (none found)")
	} else {
		for i, name := range dataDBs {
			fmt.Printf("  %d. %s\n", i+1, name)
		}
	}
	fmt.Printf("  %d. Enter custom database name\n", len(dataDBs)+1)

	for {
		fmt.Print("\nSelect database number: ")
		input, err := reader.ReadString('\n')
		if err != nil {
			return "", fmt.Errorf("failed to read input: %w", err)
		}
		input = strings.TrimSpace(input)

		if input == "" {
			fmt.Println("Please enter a selection.")
			continue
		}

		choice, err := strconv.Atoi(input)
		if err != nil {
			fmt.Println("Invalid number. Try again.")
			continue
		}

		if choice >= 1 && choice <= len(dataDBs) {
			selected := dataDBs[choice-1]
			fmt.Printf("Selected database: %s\n", selected)
			return selected, nil
		}

		if choice == len(dataDBs)+1 {
			fmt.Print("Enter database name: ")
			custom, err := reader.ReadString('\n')
			if err != nil {
				return "", fmt.Errorf("failed to read input: %w", err)
			}
			custom = strings.TrimSpace(custom)
			if custom == "" {
				fmt.Println("Database name cannot be empty.")
				continue
			}
			fmt.Printf("Selected database: %s\n", custom)
			return custom, nil
		}

		fmt.Println("Invalid selection. Try again.")
	}
}

func listCollections(ctx context.Context, db *mongo.Database) ([]string, error) {
	names, err := db.ListCollectionNames(ctx, bson.M{})
	if err != nil {
		return nil, fmt.Errorf("failed to list collections: %w", err)
	}

	var collections []string
	for _, name := range names {
		if !strings.HasPrefix(name, "system.") {
			collections = append(collections, name)
		}
	}
	sort.Strings(collections)
	return collections, nil
}

func discoverHeaders(ctx context.Context, db *mongo.Database, collectionName string) ([]string, int, error) {
	headerKeys := make(map[string]bool)
	docCount := 0

	collection := db.Collection(collectionName)
	cursor, err := collection.Find(ctx, bson.M{})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to query collection: %w", err)
	}
	defer cursor.Close(ctx)

	for cursor.Next(ctx) {
		var doc bson.M
		if err := cursor.Decode(&doc); err != nil {
			return nil, 0, fmt.Errorf("failed to decode document: %w", err)
		}
		collectKeysFromDoc(doc, headerKeys)
		docCount++
	}
	if err := cursor.Err(); err != nil {
		return nil, 0, fmt.Errorf("cursor error: %w", err)
	}

	elementHeaders := make([]string, 0, len(headerKeys))
	for key := range headerKeys {
		elementHeaders = append(elementHeaders, key)
	}
	sort.Strings(elementHeaders)

	headers := make([]string, 0, len(elementHeaders)+1)
	headers = append(headers, "site")
	headers = append(headers, elementHeaders...)

	return headers, docCount, nil
}

func writeCollectionCSV(
	ctx context.Context,
	db *mongo.Database,
	collectionName string,
	mappings []SiteMapping,
	netIDToSites map[string][]string,
	headers []string,
	csvPath string,
	stats *patientStats,
) (int, int, error) {
	elementHeaders := headers[1:]

	file, err := os.Create(csvPath)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to create CSV file: %w", err)
	}
	defer file.Close()

	writer := csv.NewWriter(file)
	defer writer.Flush()

	if err := writer.Write(headers); err != nil {
		return 0, 0, fmt.Errorf("failed to write headers: %w", err)
	}

	warnings := 0
	rows := 0

	collection := db.Collection(collectionName)
	cursor, err := collection.Find(ctx, bson.M{})
	if err != nil {
		return 0, 0, fmt.Errorf("failed to query collection: %w", err)
	}
	defer cursor.Close(ctx)

	for cursor.Next(ctx) {
		var doc bson.M
		if err := cursor.Decode(&doc); err != nil {
			return rows, warnings, fmt.Errorf("failed to decode document: %w", err)
		}

		site := resolveSite(doc, mappings, netIDToSites)
		if site == "" {
			netID := getNetID(doc)
			if netID != "" {
				fmt.Printf("  Warning: unknown net_id %q in %s, writing row with empty site\n", netID, collectionName)
				warnings++
			}
		}

		subjectKey := getSubjectKey(doc)
		stats.record(collectionName, site, subjectKey)

		row := buildRow(site, doc, elementHeaders)
		if err := writer.Write(row); err != nil {
			return rows, warnings, fmt.Errorf("failed to write row: %w", err)
		}
		rows++
	}
	if err := cursor.Err(); err != nil {
		return rows, warnings, fmt.Errorf("cursor error: %w", err)
	}

	return rows, warnings, nil
}

func resolveSite(doc bson.M, mappings []SiteMapping, netIDToSites map[string][]string) string {
	netID := getNetID(doc)
	if netID == "" {
		return ""
	}

	sites, ok := netIDToSites[netID]
	if !ok || len(sites) == 0 {
		return ""
	}
	if len(sites) == 1 {
		return sites[0]
	}

	srcSubjectID := getSrcSubjectID(doc)
	if strings.HasPrefix(strings.ToUpper(srcSubjectID), "SPARC") {
		return "SPARC-XP"
	}
	return "JASPer"
}

func fetchDictionaries(dataDir, sharedDictsDir, cycleDictsDir string, force bool) (fetched, copied, errors int) {
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		fmt.Printf("  Error reading data directory: %v\n", err)
		return 0, 0, 1
	}

	client := &http.Client{Timeout: 30 * time.Second}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		filename := entry.Name()
		if !strings.HasSuffix(strings.ToLower(filename), ".csv") {
			continue
		}

		structureName := strings.TrimSuffix(filename, ".csv")
		if structureName == "" {
			continue
		}

		dictFilename := structureName + "_dict.csv"
		sharedPath := filepath.Join(sharedDictsDir, dictFilename)
		cyclePath := filepath.Join(cycleDictsDir, dictFilename)

		if !force {
			if info, err := os.Stat(sharedPath); err == nil && info.Size() > 0 {
				if err := copyFile(sharedPath, cyclePath); err != nil {
					fmt.Printf("  Error copying %s: %v\n", dictFilename, err)
					errors++
					continue
				}
				fmt.Printf("  Copied from cache: %s\n", dictFilename)
				copied++
				continue
			}
		}

		fmt.Printf("  Fetching: %s\n", structureName)
		apiURL := fmt.Sprintf("%s/%s/csv", ndaAPIBaseURL, structureName)

		resp, err := client.Get(apiURL)
		if err != nil {
			fmt.Printf("    Error fetching %s: %v\n", structureName, err)
			errors++
			continue
		}

		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			fmt.Printf("    Error reading response for %s: %v\n", structureName, err)
			errors++
			continue
		}

		if resp.StatusCode != http.StatusOK {
			fmt.Printf("    Error: %s returned status %d (%s)\n", structureName, resp.StatusCode, resp.Status)
			errors++
			continue
		}

		if err := os.WriteFile(sharedPath, body, 0644); err != nil {
			fmt.Printf("    Error writing shared dict %s: %v\n", sharedPath, err)
			errors++
			continue
		}
		if err := os.WriteFile(cyclePath, body, 0644); err != nil {
			fmt.Printf("    Error writing cycle dict %s: %v\n", cyclePath, err)
			errors++
			continue
		}

		fmt.Printf("    Saved: %s\n", dictFilename)
		fetched++
	}

	return fetched, copied, errors
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()

	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Close()
}

func writeStatsCSV(statsDir, cycleName, mongoDB string, stats *patientStats) error {
	summaryPath := filepath.Join(statsDir, "cycle_summary.csv")
	summaryFile, err := os.Create(summaryPath)
	if err != nil {
		return fmt.Errorf("creating cycle_summary.csv: %w", err)
	}
	summaryWriter := csv.NewWriter(summaryFile)
	if err := summaryWriter.Write([]string{"cycle", "mongo_database", "total_data_structures", "total_unique_patients"}); err != nil {
		summaryFile.Close()
		return err
	}
	if err := summaryWriter.Write([]string{
		cycleName,
		mongoDB,
		strconv.Itoa(len(stats.structureSubjectKeys)),
		strconv.Itoa(len(stats.globalSubjectKeys)),
	}); err != nil {
		summaryFile.Close()
		return err
	}
	summaryWriter.Flush()
	summaryFile.Close()

	perStructurePath := filepath.Join(statsDir, "patients_per_structure.csv")
	perStructureFile, err := os.Create(perStructurePath)
	if err != nil {
		return fmt.Errorf("creating patients_per_structure.csv: %w", err)
	}
	perStructureWriter := csv.NewWriter(perStructureFile)
	if err := perStructureWriter.Write([]string{"data_structure", "unique_patient_count"}); err != nil {
		perStructureFile.Close()
		return err
	}

	structures := make([]string, 0, len(stats.structureSubjectKeys))
	for name := range stats.structureSubjectKeys {
		structures = append(structures, name)
	}
	sort.Strings(structures)

	for _, name := range structures {
		if err := perStructureWriter.Write([]string{
			name,
			strconv.Itoa(len(stats.structureSubjectKeys[name])),
		}); err != nil {
			perStructureFile.Close()
			return err
		}
	}
	perStructureWriter.Flush()
	perStructureFile.Close()

	perSitePath := filepath.Join(statsDir, "patients_per_structure_per_site.csv")
	perSiteFile, err := os.Create(perSitePath)
	if err != nil {
		return fmt.Errorf("creating patients_per_structure_per_site.csv: %w", err)
	}
	perSiteWriter := csv.NewWriter(perSiteFile)
	if err := perSiteWriter.Write([]string{"data_structure", "site", "unique_patient_count"}); err != nil {
		perSiteFile.Close()
		return err
	}

	type siteRow struct {
		structure string
		site      string
		count     int
	}
	var siteRows []siteRow
	for structure, sites := range stats.structureSiteSubjectKeys {
		for site, keys := range sites {
			siteRows = append(siteRows, siteRow{structure, site, len(keys)})
		}
	}
	sort.Slice(siteRows, func(i, j int) bool {
		if siteRows[i].structure != siteRows[j].structure {
			return siteRows[i].structure < siteRows[j].structure
		}
		return siteRows[i].site < siteRows[j].site
	})

	for _, row := range siteRows {
		if err := perSiteWriter.Write([]string{
			row.structure,
			row.site,
			strconv.Itoa(row.count),
		}); err != nil {
			perSiteFile.Close()
			return err
		}
	}
	perSiteWriter.Flush()
	perSiteFile.Close()

	return nil
}

func printSummary(result *pipelineResult) {
	fmt.Printf("\n%s\n", strings.Repeat("=", 60))
	fmt.Println("Pipeline Summary")
	fmt.Printf("  Cycle directory:     %s\n", result.cycleDir)
	fmt.Printf("  MongoDB database:    %s\n", result.mongoDatabase)
	fmt.Println()
	fmt.Println("  Data CSVs:")
	fmt.Printf("    Created:             %d\n", result.csvCreated)
	fmt.Printf("    Skipped (no data):   %d\n", result.csvSkipped)
	fmt.Printf("    Site warnings:       %d\n", result.siteWarnings)
	fmt.Printf("    Errors:              %d\n", result.csvErrors)
	fmt.Println()
	fmt.Println("  Patient stats:")
	fmt.Printf("    Data structures:     %d\n", len(result.stats.structureSubjectKeys))
	fmt.Printf("    Unique patients:     %d\n", len(result.stats.globalSubjectKeys))
	if result.stats.emptySubjectKeyRows > 0 {
		fmt.Printf("    Rows w/o subjectkey: %d (excluded from counts)\n", result.stats.emptySubjectKeyRows)
	}
	if result.registryPath != "" {
		fmt.Println()
		fmt.Println("  Subject registry:")
		fmt.Printf("    Cycle file:          %s\n", result.registryPath)
		if result.rootRegistryPath != "" && result.rootRegistryPath != result.registryPath {
			fmt.Printf("    Canonical file:      %s\n", result.rootRegistryPath)
		}
		fmt.Printf("    Sites:               %d\n", result.registrySites)
		fmt.Printf("    Unique patients:     %d\n", result.registryPatients)
		fmt.Printf("    Site enrollments:    %d\n", result.registryEnrollments)
		if result.registryMultiSite > 0 {
			fmt.Printf("    Multi-site GUIDs:    %d\n", result.registryMultiSite)
		}
		fmt.Printf("    Newly added:         %d\n", result.registryAdded)
	}
	fmt.Println()
	fmt.Println("  Data dictionaries:")
	fmt.Printf("    Fetched from API:    %d\n", result.dictsFetched)
	fmt.Printf("    Copied from cache:   %d\n", result.dictsCopied)
	fmt.Printf("    Errors:              %d\n", result.dictErrors)
	fmt.Println()
	fmt.Println("Cycle data pipeline complete!")
}

func updateSubjectRegistry(cfg *pipelineConfig, dataDir, cycleRegistryPath string, result *pipelineResult) error {
	previousPath, err := subjectregistry.ResolvePrevious(cfg.previousRegistry, cfg.registry)
	if err != nil {
		return err
	}

	reg := subjectregistry.New()
	if previousPath != "" {
		loaded, err := subjectregistry.Load(previousPath)
		if err != nil {
			return err
		}
		reg = loaded
		fmt.Printf("  Loaded previous registry: %s (%d patients)\n", previousPath, reg.TotalPatients)
	} else {
		fmt.Println("  No previous registry found; starting empty")
	}

	stats, err := subjectregistry.ScanDataDir(reg, dataDir)
	if err != nil {
		return err
	}

	reg.Source = dataDir
	reg.GeneratedAt = time.Now().UTC().Format(time.RFC3339)

	paths := []string{cycleRegistryPath}
	if strings.TrimSpace(cfg.registry) != "" {
		paths = append(paths, cfg.registry)
	}
	if err := subjectregistry.SaveCopies(reg, paths...); err != nil {
		return err
	}

	result.registryPath = cycleRegistryPath
	result.rootRegistryPath = cfg.registry
	result.registryPatients = reg.TotalPatients
	result.registrySites = len(reg.Sites)
	result.registryAdded = stats.Added
	result.registryEnrollments = reg.TotalSiteEnrollments
	result.registryMultiSite = reg.MultiSitePatients
	return nil
}

func collectKeysFromDoc(doc bson.M, headerKeys map[string]bool) {
	for key := range doc {
		if !isIgnoredField(key) {
			headerKeys[key] = true
		}
	}
}

func isIgnoredField(key string) bool {
	return ignoredFields[strings.ToLower(key)]
}

func getNetID(doc bson.M) string {
	return getDocStringField(doc, "net_id")
}

func getSubjectKey(doc bson.M) string {
	return getDocStringField(doc, "subjectkey")
}

func getSrcSubjectID(doc bson.M) string {
	return getDocStringField(doc, "src_subject_id")
}

func getDocStringField(doc bson.M, field string) string {
	val := getDocValueByHeader(doc, field)
	if val == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprintf("%v", val))
}

func buildRow(site string, doc bson.M, elementHeaders []string) []string {
	row := make([]string, len(elementHeaders)+1)
	row[0] = site

	for i, header := range elementHeaders {
		val := getDocValueByHeader(doc, header)
		if val != nil {
			row[i+1] = fmt.Sprintf("%v", val)
		}
	}

	return row
}

func getDocValueByHeader(doc bson.M, header string) interface{} {
	if val, ok := doc[header]; ok && val != nil {
		return val
	}
	for key, val := range doc {
		if strings.EqualFold(key, header) && val != nil {
			return val
		}
	}
	return nil
}
