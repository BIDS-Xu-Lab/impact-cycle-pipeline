package subjectregistry

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const UnknownSiteLabel = "(unknown)"

type Registry struct {
	TotalPatients        int              `json:"total_patients"`
	TotalSiteEnrollments int              `json:"total_site_enrollments"`
	MultiSitePatients    int              `json:"multi_site_patients"`
	GeneratedAt          string           `json:"generated_at"`
	Source               string           `json:"source,omitempty"`
	Sites                map[string]*Site `json:"sites"`
}

type Site struct {
	PatientCount int                 `json:"patient_count"`
	Subjects     map[string]*Subject `json:"subjects"`
}

type Subject struct {
	SrcSubjectID string   `json:"src_subject_id"`
	Structures   []string `json:"structures"`
	OtherSites   []string `json:"other_sites"`
}

type MergeStats struct {
	Added        int
	Enrollments  int
	Updated      int
	SkippedEmpty int
	SrcConflicts int
}

type Lookups struct {
	BySubjectKey map[string][]string
	ByKeySrcSite map[string]map[string]string
	BySrcSite    map[string]map[string]struct{}
}

func New() *Registry {
	return &Registry{
		Sites: make(map[string]*Site),
	}
}

func Load(path string) (*Registry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	reg := New()
	if err := json.Unmarshal(data, reg); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	if reg.Sites == nil {
		reg.Sites = make(map[string]*Site)
	}
	for _, site := range reg.Sites {
		if site.Subjects == nil {
			site.Subjects = make(map[string]*Subject)
		}
		for _, subj := range site.Subjects {
			if subj.Structures == nil {
				subj.Structures = []string{}
			}
			if subj.OtherSites == nil {
				subj.OtherSites = []string{}
			}
		}
	}
	reg.recomputeCounts()
	return reg, nil
}

func LoadIfExists(path string) (*Registry, bool, error) {
	if path == "" {
		return New(), false, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return New(), false, nil
		}
		return nil, false, err
	}
	if info.IsDir() || info.Size() == 0 {
		return New(), false, nil
	}
	reg, err := Load(path)
	if err != nil {
		return nil, false, err
	}
	return reg, true, nil
}

func ResolvePrevious(previousRegistry, registry string) (string, error) {
	if strings.TrimSpace(previousRegistry) != "" {
		return previousRegistry, nil
	}
	if strings.TrimSpace(registry) == "" {
		return "", nil
	}
	info, err := os.Stat(registry)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	if info.IsDir() || info.Size() == 0 {
		return "", nil
	}
	return registry, nil
}

func Save(reg *Registry, path string) error {
	dir := filepath.Dir(path)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("creating directory for %s: %w", path, err)
		}
	}
	reg.recomputeCounts()
	if reg.GeneratedAt == "" {
		reg.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
	}

	data, err := MarshalPretty(reg)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

func MarshalPretty(reg *Registry) ([]byte, error) {
	compact, err := marshalSorted(reg)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, compact, "", "  "); err != nil {
		return nil, err
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

func SaveCopies(reg *Registry, paths ...string) error {
	for _, path := range paths {
		if strings.TrimSpace(path) == "" {
			continue
		}
		if err := Save(reg, path); err != nil {
			return fmt.Errorf("writing %s: %w", path, err)
		}
	}
	return nil
}

func ScanDataDir(reg *Registry, dataDir string) (MergeStats, error) {
	stats := MergeStats{}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return stats, fmt.Errorf("reading data directory %s: %w", dataDir, err)
	}

	srcWarned := map[string]struct{}{}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(strings.ToLower(name), ".csv") {
			continue
		}
		structure := strings.TrimSuffix(name, filepath.Ext(name))
		path := filepath.Join(dataDir, name)
		fileStats, err := scanCSV(reg, path, structure, srcWarned)
		if err != nil {
			return stats, fmt.Errorf("%s: %w", path, err)
		}
		stats.Added += fileStats.Added
		stats.Enrollments += fileStats.Enrollments
		stats.Updated += fileStats.Updated
		stats.SkippedEmpty += fileStats.SkippedEmpty
		stats.SrcConflicts += fileStats.SrcConflicts
	}

	reg.recomputeCounts()
	return stats, nil
}

func MergeSubject(reg *Registry, site, subjectKey, srcSubjectID, structure string) (added, enrolled, updated bool, srcConflict bool) {
	subjectKey = strings.TrimSpace(subjectKey)
	if subjectKey == "" {
		return false, false, false, false
	}
	site = strings.TrimSpace(site)
	if site == "" {
		site = UnknownSiteLabel
	}
	srcSubjectID = strings.TrimSpace(srcSubjectID)
	structure = strings.TrimSpace(structure)

	if reg.Sites == nil {
		reg.Sites = make(map[string]*Site)
	}
	siteEntry := reg.Sites[site]
	if siteEntry == nil {
		siteEntry = &Site{Subjects: make(map[string]*Subject)}
		reg.Sites[site] = siteEntry
	}
	if siteEntry.Subjects == nil {
		siteEntry.Subjects = make(map[string]*Subject)
	}

	if existing := siteEntry.Subjects[subjectKey]; existing != nil {
		changed := false
		if existing.SrcSubjectID == "" && srcSubjectID != "" {
			existing.SrcSubjectID = srcSubjectID
			changed = true
		} else if srcSubjectID != "" && existing.SrcSubjectID != "" && existing.SrcSubjectID != srcSubjectID {
			srcConflict = true
		}
		if structure != "" && addStructure(existing, structure) {
			changed = true
		}
		return false, false, changed, srcConflict
	}

	subj := &Subject{SrcSubjectID: srcSubjectID, Structures: []string{}, OtherSites: []string{}}
	if structure != "" {
		subj.Structures = []string{structure}
	}
	siteEntry.Subjects[subjectKey] = subj
	return !subjectExistsElsewhere(reg, site, subjectKey), true, false, false
}

func BuildLookups(reg *Registry) *Lookups {
	lookups := &Lookups{
		BySubjectKey: make(map[string][]string),
		ByKeySrcSite: make(map[string]map[string]string),
		BySrcSite:    make(map[string]map[string]struct{}),
	}
	if reg == nil {
		return lookups
	}
	for siteName, site := range reg.Sites {
		if site == nil {
			continue
		}
		for subjectKey, subj := range site.Subjects {
			lookups.BySubjectKey[subjectKey] = append(lookups.BySubjectKey[subjectKey], siteName)
			if subj == nil {
				continue
			}
			src := strings.TrimSpace(subj.SrcSubjectID)
			if src == "" {
				continue
			}
			if lookups.ByKeySrcSite[subjectKey] == nil {
				lookups.ByKeySrcSite[subjectKey] = make(map[string]string)
			}
			lookups.ByKeySrcSite[subjectKey][src] = siteName
			sites := lookups.BySrcSite[src]
			if sites == nil {
				sites = make(map[string]struct{})
				lookups.BySrcSite[src] = sites
			}
			sites[siteName] = struct{}{}
		}
	}
	for key, sites := range lookups.BySubjectKey {
		sort.Strings(sites)
		lookups.BySubjectKey[key] = sites
	}
	return lookups
}

func (l *Lookups) SiteForSubjectKey(subjectKey, srcSubjectID string) (string, bool) {
	if l == nil {
		return "", false
	}
	key := strings.TrimSpace(subjectKey)
	sites := l.BySubjectKey[key]
	if len(sites) == 1 {
		return sites[0], true
	}
	if len(sites) > 1 {
		src := strings.TrimSpace(srcSubjectID)
		if src != "" {
			if site, ok := l.ByKeySrcSite[key][src]; ok && site != "" {
				return site, true
			}
		}
		return "", false
	}
	return "", false
}

func (l *Lookups) UniqueSiteForSrc(srcSubjectID string) (string, bool) {
	if l == nil {
		return "", false
	}
	src := strings.TrimSpace(srcSubjectID)
	if src == "" {
		return "", false
	}
	sites := l.BySrcSite[src]
	if len(sites) != 1 {
		return "", false
	}
	for site := range sites {
		return site, true
	}
	return "", false
}

func scanCSV(reg *Registry, path, structure string, srcWarned map[string]struct{}) (MergeStats, error) {
	stats := MergeStats{}
	file, err := os.Open(path)
	if err != nil {
		return stats, err
	}
	defer file.Close()

	reader := csv.NewReader(file)
	reader.FieldsPerRecord = -1
	reader.LazyQuotes = true

	header, err := reader.Read()
	if err == io.EOF {
		return stats, nil
	}
	if err != nil {
		return stats, err
	}

	siteIdx := columnIndex(header, "site")
	subjectIdx := columnIndex(header, "subjectkey")
	srcIdx := columnIndex(header, "src_subject_id")
	if subjectIdx < 0 {
		return stats, fmt.Errorf("missing subjectkey column")
	}

	for {
		row, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return stats, err
		}

		subjectKey := cell(row, subjectIdx)
		if subjectKey == "" {
			stats.SkippedEmpty++
			continue
		}
		site := ""
		if siteIdx >= 0 {
			site = cell(row, siteIdx)
		}
		src := ""
		if srcIdx >= 0 {
			src = cell(row, srcIdx)
		}

		added, enrolled, updated, srcConflict := MergeSubject(reg, site, subjectKey, src, structure)
		if added {
			stats.Added++
		}
		if enrolled {
			stats.Enrollments++
		} else if updated {
			stats.Updated++
		}
		if srcConflict {
			stats.SrcConflicts++
			warnKey := subjectKey + "\x1f" + siteOrUnknown(site)
			if _, seen := srcWarned[warnKey]; !seen {
				srcWarned[warnKey] = struct{}{}
				fmt.Printf("  Warning: src_subject_id conflict for %s at %s (kept existing)\n", subjectKey, siteOrUnknown(site))
			}
		}
	}

	return stats, nil
}

func subjectExistsElsewhere(reg *Registry, skipSite, subjectKey string) bool {
	if reg == nil {
		return false
	}
	for siteName, site := range reg.Sites {
		if site == nil || siteName == skipSite {
			continue
		}
		if _, ok := site.Subjects[subjectKey]; ok {
			return true
		}
	}
	return false
}

func addStructure(subj *Subject, structure string) bool {
	for _, existing := range subj.Structures {
		if existing == structure {
			return false
		}
	}
	subj.Structures = append(subj.Structures, structure)
	sort.Strings(subj.Structures)
	return true
}

func (reg *Registry) recomputeCounts() {
	sitesByKey := map[string][]string{}
	enrollments := 0
	for siteName, site := range reg.Sites {
		if site == nil {
			continue
		}
		if site.Subjects == nil {
			site.Subjects = make(map[string]*Subject)
		}
		for key, subj := range site.Subjects {
			sort.Strings(subj.Structures)
			sitesByKey[key] = append(sitesByKey[key], siteName)
		}
		site.PatientCount = len(site.Subjects)
		enrollments += site.PatientCount
	}
	for key, sites := range sitesByKey {
		sort.Strings(sites)
		sitesByKey[key] = sites
	}

	multi := 0
	for key, sites := range sitesByKey {
		if len(sites) > 1 {
			multi++
		}
		for _, siteName := range sites {
			subj := reg.Sites[siteName].Subjects[key]
			others := make([]string, 0, len(sites)-1)
			for _, name := range sites {
				if name != siteName {
					others = append(others, name)
				}
			}
			subj.OtherSites = others
		}
	}

	reg.TotalPatients = len(sitesByKey)
	reg.TotalSiteEnrollments = enrollments
	reg.MultiSitePatients = multi
}

func columnIndex(header []string, name string) int {
	for i, col := range header {
		if strings.EqualFold(strings.TrimSpace(col), name) {
			return i
		}
	}
	return -1
}

func cell(row []string, idx int) string {
	if idx < 0 || idx >= len(row) {
		return ""
	}
	return strings.TrimSpace(row[idx])
}

func siteOrUnknown(site string) string {
	if strings.TrimSpace(site) == "" {
		return UnknownSiteLabel
	}
	return site
}

func marshalSorted(reg *Registry) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	if err := writeJSONKeyVal(&buf, "total_patients", reg.TotalPatients, true); err != nil {
		return nil, err
	}
	if err := writeJSONKeyVal(&buf, "total_site_enrollments", reg.TotalSiteEnrollments, false); err != nil {
		return nil, err
	}
	if err := writeJSONKeyVal(&buf, "multi_site_patients", reg.MultiSitePatients, false); err != nil {
		return nil, err
	}
	if err := writeJSONKeyVal(&buf, "generated_at", reg.GeneratedAt, false); err != nil {
		return nil, err
	}
	if reg.Source != "" {
		if err := writeJSONKeyVal(&buf, "source", reg.Source, false); err != nil {
			return nil, err
		}
	}

	siteNames := make([]string, 0, len(reg.Sites))
	for name := range reg.Sites {
		siteNames = append(siteNames, name)
	}
	sort.Strings(siteNames)

	buf.WriteString(`,"sites":{`)
	for i, siteName := range siteNames {
		if i > 0 {
			buf.WriteByte(',')
		}
		nameJSON, err := json.Marshal(siteName)
		if err != nil {
			return nil, err
		}
		buf.Write(nameJSON)
		buf.WriteByte(':')

		site := reg.Sites[siteName]
		subjectKeys := make([]string, 0, len(site.Subjects))
		for key := range site.Subjects {
			subjectKeys = append(subjectKeys, key)
		}
		sort.Strings(subjectKeys)

		buf.WriteByte('{')
		if err := writeJSONKeyVal(&buf, "patient_count", site.PatientCount, true); err != nil {
			return nil, err
		}
		buf.WriteString(`,"subjects":{`)
		for j, key := range subjectKeys {
			if j > 0 {
				buf.WriteByte(',')
			}
			keyJSON, err := json.Marshal(key)
			if err != nil {
				return nil, err
			}
			buf.Write(keyJSON)
			buf.WriteByte(':')

			subj := site.Subjects[key]
			buf.WriteByte('{')
			if err := writeJSONKeyVal(&buf, "src_subject_id", subj.SrcSubjectID, true); err != nil {
				return nil, err
			}
			if err := writeJSONKeyVal(&buf, "structures", sortedCopy(subj.Structures), false); err != nil {
				return nil, err
			}
			if err := writeJSONKeyVal(&buf, "other_sites", sortedCopy(subj.OtherSites), false); err != nil {
				return nil, err
			}
			buf.WriteByte('}')
		}
		buf.WriteString(`}}`)
	}
	buf.WriteString(`}}`)
	return buf.Bytes(), nil
}

func sortedCopy(values []string) []string {
	out := make([]string, 0, len(values))
	out = append(out, values...)
	sort.Strings(out)
	return out
}

func writeJSONKeyVal(buf *bytes.Buffer, key string, val interface{}, first bool) error {
	if !first {
		buf.WriteByte(',')
	}
	keyJSON, err := json.Marshal(key)
	if err != nil {
		return err
	}
	buf.Write(keyJSON)
	buf.WriteByte(':')
	valJSON, err := json.Marshal(val)
	if err != nil {
		return err
	}
	buf.Write(valJSON)
	return nil
}
