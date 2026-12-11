// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package scanreport

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	pb "github.com/sonar-solutions/sonar-migration-tool/internal/scanreport/proto"
)

// ComponentRef tracks the mapping between SonarQube component keys and
// protobuf integer references used in the scanner report.
type ComponentRef struct {
	refs    map[string]int32
	nextRef int32
}

// NewComponentRef creates a new ref allocator starting at 1.
func NewComponentRef() *ComponentRef {
	return &ComponentRef{refs: make(map[string]int32), nextRef: 1}
}

// Refs returns the internal key-to-ref map for read access.
func (cr *ComponentRef) Refs() map[string]int32 {
	return cr.refs
}

// Get returns the ref for a component key, allocating a new one if needed.
func (cr *ComponentRef) Get(key string) int32 {
	if ref, ok := cr.refs[key]; ok {
		return ref
	}
	ref := cr.nextRef
	cr.refs[key] = ref
	cr.nextRef++
	return ref
}

// QProfileInfo holds quality profile info needed for the metadata message.
type QProfileInfo struct {
	Key            string
	Name           string
	Language       string
	RulesUpdatedAt time.Time
}

// MetadataInput holds the inputs for building the Metadata protobuf message.
type MetadataInput struct {
	AnalysisDate        time.Time
	OrgKey              string
	ProjectKey          string
	BranchName          string
	ReferenceBranchName string
	BranchType          pb.Metadata_BranchType
	ProjectVersion      string
	QProfiles           []QProfileInfo
	FileCountByExt      map[string]int32
	// AnalysisUUID is the id returned by the SonarCloud "Create analysis"
	// handshake; it binds this report to the pre-created analysis/branch row
	// (metadata field 19). Set for every branch, main included; empty only when
	// the main branch's best-effort handshake failed.
	AnalysisUUID string
}

// BuildMetadata constructs the Metadata protobuf message.
func BuildMetadata(input MetadataInput, rootRef int32) *pb.Metadata {
	scmRevision := randomHex(20)
	if input.ProjectVersion == "" {
		input.ProjectVersion = "1.0.0"
	}

	refBranch := input.ReferenceBranchName
	if refBranch == "" {
		refBranch = input.BranchName
	}

	qprofiles := make(map[string]*pb.Metadata_QProfile, len(input.QProfiles))
	for _, qp := range input.QProfiles {
		rulesUpdated := qp.RulesUpdatedAt.UnixMilli()
		if rulesUpdated <= 0 {
			rulesUpdated = input.AnalysisDate.UnixMilli()
		}
		qprofiles[qp.Language] = &pb.Metadata_QProfile{
			Key:            qp.Key,
			Name:           qp.Name,
			Language:       qp.Language,
			RulesUpdatedAt: rulesUpdated,
		}
	}

	fileCounts := input.FileCountByExt
	if fileCounts == nil {
		fileCounts = make(map[string]int32)
	}

	return &pb.Metadata{
		AnalysisDate:                    input.AnalysisDate.UnixMilli(),
		OrganizationKey:                 input.OrgKey,
		ProjectKey:                      input.ProjectKey,
		RootComponentRef:                rootRef,
		BranchName:                      input.BranchName,
		BranchType:                      input.BranchType,
		ReferenceBranchName:             refBranch,
		ScmRevisionId:                   scmRevision,
		ProjectVersion:                  input.ProjectVersion,
		QprofilesPerLanguage:            qprofiles,
		AnalyzedIndexedFileCountPerType: fileCounts,
		AnalysisUuid:                    input.AnalysisUUID,
	}
}

// ComponentInput holds extracted component data for building Component messages.
type ComponentInput struct {
	Key      string
	Name     string
	Path     string // project-relative path
	Language string
	Lines    int32
}

// BuildComponents creates the project root component and file components.
// Returns the root component, file components, and the ComponentRef tracker.
func BuildComponents(projectKey string, files []ComponentInput) (*pb.Component, []*pb.Component, *ComponentRef) {
	cr := NewComponentRef()
	rootRef := cr.Get(projectKey)

	childRefs := make([]int32, 0, len(files))
	fileComponents := make([]*pb.Component, 0, len(files))

	for _, f := range files {
		ref := cr.Get(f.Key)
		childRefs = append(childRefs, ref)
		fileComponents = append(fileComponents, &pb.Component{
			Ref:                 ref,
			Type:                pb.Component_FILE,
			Language:            sanitizeLanguage(f.Language),
			Lines:               f.Lines,
			Status:              pb.Component_ADDED,
			ProjectRelativePath: f.Path,
			// Key is intentionally omitted for FILE components — only PROJECT gets a key.
			// Setting Key on files causes CE processing errors in SonarCloud.
		})
	}

	root := &pb.Component{
		Ref:      rootRef,
		Type:     pb.Component_PROJECT,
		Key:      projectKey,
		ChildRef: childRefs,
	}

	return root, fileComponents, cr
}

// IssueInput holds extracted issue data for building Issue protobuf messages.
type IssueInput struct {
	Key          string    // original SonarQube issue key — used for BackdateChangesets
	CreationDate time.Time // original creation date — used for BackdateChangesets
	RuleRepo     string
	RuleKey      string
	Message      string
	Severity     string
	StartLine    int32
	EndLine      int32
	StartOff     int32
	EndOff       int32
	Component    string // component key for ref lookup
}

// BuildIssues groups issues by component ref and returns a map of ref->[]Issue.
func BuildIssues(issues []IssueInput, cr *ComponentRef) map[int32][]*pb.Issue {
	result := make(map[int32][]*pb.Issue)
	for _, iss := range issues {
		ref, ok := cr.refs[iss.Component]
		if !ok {
			continue
		}
		pbIssue := &pb.Issue{
			RuleRepository: iss.RuleRepo,
			RuleKey:        iss.RuleKey,
			Msg:            iss.Message,
		}
		if sev := mapSeverity(iss.Severity); sev != pb.Severity_UNSET_SEVERITY {
			pbIssue.OverriddenSeverity = &sev
		}
		if iss.StartLine > 0 {
			pbIssue.TextRange = &pb.TextRange{
				StartLine:   iss.StartLine,
				EndLine:     iss.EndLine,
				StartOffset: iss.StartOff,
				EndOffset:   iss.EndOff,
			}
		}
		result[ref] = append(result[ref], pbIssue)
	}
	return result
}

// ExternalIssueInput holds extracted data for building ExternalIssue protobuf messages.
type ExternalIssueInput struct {
	EngineID     string
	RuleID       string
	Message      string
	Severity     string
	Type         string // CODE_SMELL, BUG, VULNERABILITY
	StartLine    int32
	EndLine      int32
	StartOff     int32
	EndOff       int32
	Component    string
	CreationDate time.Time
	// MQR (clean-code) fields. SonarCloud's CE requires every external issue
	// to carry at least one impact and a clean-code attribute. Effort is the
	// raw SonarQube effort/debt string (e.g. "5min"); Impacts/CleanCodeAttribute
	// are honored when extracted and otherwise derived from Type+Severity.
	Effort             string
	CleanCodeAttribute string
	Impacts            []ImpactInput
}

// BuildExternalIssues groups external issues by component ref and returns a map of ref->[]ExternalIssue.
func BuildExternalIssues(issues []ExternalIssueInput, cr *ComponentRef) map[int32][]*pb.ExternalIssue {
	result := make(map[int32][]*pb.ExternalIssue)
	for _, iss := range issues {
		ref, ok := cr.refs[iss.Component]
		if !ok {
			continue
		}
		// Mirror CloudVoyager build-one-external-issue.js: always set
		// severity, effort, type, cleanCodeAttribute, and >=1 impact so the
		// CE can register the issue in the MQR model.
		cca := resolveCleanCodeAttr(iss.CleanCodeAttribute, iss.Type)
		pbIss := &pb.ExternalIssue{
			EngineId:           iss.EngineID,
			RuleId:             iss.RuleID,
			Msg:                iss.Message,
			Effort:             parseEffortToMinutes(iss.Effort),
			Impacts:            resolveImpacts(iss.Impacts, iss.Type, iss.Severity),
			CleanCodeAttribute: &cca,
		}
		if sev := mapSeverity(iss.Severity); sev != pb.Severity_UNSET_SEVERITY {
			pbIss.Severity = &sev
		}
		if it := mapIssueType(iss.Type); it != pb.IssueType_ISSUE_TYPE_UNSET {
			pbIss.Type = &it
		}
		if iss.StartLine > 0 {
			pbIss.TextRange = &pb.TextRange{
				StartLine:   iss.StartLine,
				EndLine:     iss.EndLine,
				StartOffset: iss.StartOff,
				EndOffset:   iss.EndOff,
			}
		}
		result[ref] = append(result[ref], pbIss)
	}
	return result
}

// AdHocRuleInput holds data for building AdHocRule messages.
type AdHocRuleInput struct {
	EngineID    string
	RuleID      string
	Name        string
	Description string
	Severity    string
	Type        string
	// MQR (clean-code) fields, derived identically to the external issue that
	// references this ad-hoc rule. An ad-hoc rule with no impacts and an
	// unspecified clean-code attribute fails CE rule registration.
	CleanCodeAttribute string
	Impacts            []ImpactInput
}

// BuildAdHocRules creates AdHocRule protobuf messages from the input slice.
func BuildAdHocRules(rules []AdHocRuleInput) []*pb.AdHocRule {
	result := make([]*pb.AdHocRule, 0, len(rules))
	for _, r := range rules {
		// Mirror CloudVoyager collect-ad-hoc-rule.js: always set
		// cleanCodeAttribute and >=1 defaultImpact (same values as the
		// external issue), so the CE can register the ad-hoc rule.
		cca := resolveCleanCodeAttr(r.CleanCodeAttribute, r.Type)
		pbr := &pb.AdHocRule{
			EngineId:           r.EngineID,
			RuleId:             r.RuleID,
			Name:               r.Name,
			Description:        r.Description,
			CleanCodeAttribute: &cca,
			DefaultImpacts:     resolveImpacts(r.Impacts, r.Type, r.Severity),
		}
		if sev := mapSeverity(r.Severity); sev != pb.Severity_UNSET_SEVERITY {
			pbr.Severity = &sev
		}
		if it := mapIssueType(r.Type); it != pb.IssueType_ISSUE_TYPE_UNSET {
			pbr.Type = &it
		}
		result = append(result, pbr)
	}
	return result
}

// MeasureInput holds a metric key-value pair for a component.
type MeasureInput struct {
	Component string
	MetricKey string
	Value     string
}

// BuildMeasures groups measures by component ref and returns a map of ref->[]Measure.
func BuildMeasures(measures []MeasureInput, cr *ComponentRef) map[int32][]*pb.Measure {
	result := make(map[int32][]*pb.Measure)
	for _, m := range measures {
		ref, ok := cr.refs[m.Component]
		if !ok {
			continue
		}
		pbm := buildMeasureValue(m.MetricKey, m.Value)
		if pbm != nil {
			result[ref] = append(result[ref], pbm)
		}
	}
	return result
}

// ActiveRuleInput holds data for building an ActiveRule message.
type ActiveRuleInput struct {
	RuleRepo    string
	RuleKey     string
	Severity    string
	QProfileKey string
	Language    string
	// Params/CreatedAt/UpdatedAt mirror the fields the SonarCloud reference
	// scanner (ActiveRulesPublisher) always sets. CreatedAt/UpdatedAt are
	// epoch milliseconds; zero values fall back to the analysis date.
	Params    map[string]string
	CreatedAt int64
	UpdatedAt int64
}

// BuildActiveRules creates ActiveRule protobuf messages from the input slice.
// defaultTSMillis is used for createdAt/updatedAt when the rule carries none,
// matching the reference scanner which always sets non-zero timestamps.
func BuildActiveRules(rules []ActiveRuleInput, defaultTSMillis int64) []*pb.ActiveRule {
	result := make([]*pb.ActiveRule, 0, len(rules))
	for _, r := range rules {
		// Mirror the SonarCloud reference scanner ActiveRulesPublisher:
		// severity defaults to MAJOR, params is always a (non-nil) map, and
		// createdAt/updatedAt are always set.
		sev := mapSeverity(r.Severity)
		if sev == pb.Severity_UNSET_SEVERITY {
			sev = pb.Severity_MAJOR
		}
		params := r.Params
		if params == nil {
			params = map[string]string{}
		}
		createdAt := r.CreatedAt
		if createdAt <= 0 {
			createdAt = defaultTSMillis
		}
		updatedAt := r.UpdatedAt
		if updatedAt <= 0 {
			updatedAt = defaultTSMillis
		}
		result = append(result, &pb.ActiveRule{
			RuleRepository: r.RuleRepo,
			RuleKey:        r.RuleKey,
			Severity:       sev,
			QProfileKey:    r.QProfileKey,
			ParamsByKey:    params,
			CreatedAt:      createdAt,
			UpdatedAt:      updatedAt,
		})
	}
	return result
}

// BlameRun is one run-length SCM blame entry from /api/sources/scm. The API
// lists a line only when its blame differs from the previous line, so each run
// begins at StartLine and continues until the next run's StartLine.
type BlameRun struct {
	StartLine int32
	Author    string
	Date      time.Time
	Revision  string
}

// BuildChangesetsFromBlame builds a Changesets message for a component from
// run-length SCM blame, expanding each run forward so every one of lineCount
// source lines is attributed to a real (revision, author, date). This makes
// the SonarCloud Code view show who changed each line and when, matching
// SonarQube Server. Lines before the first run inherit the first run; a run
// with a zero date falls back to the provided date. Returns nil if there are
// no runs or lineCount is non-positive.
func BuildChangesetsFromBlame(compRef int32, runs []BlameRun, lineCount int, fallback time.Time) *pb.Changesets {
	if len(runs) == 0 || lineCount <= 0 {
		return nil
	}
	fallbackMs := fallback.UnixMilli()

	// Deduplicate (revision, author, date) tuples into changeset entries and
	// record which entry each run maps to.
	type key struct {
		rev, author string
		date        int64
	}
	idxByKey := make(map[key]int32)
	var entries []*pb.Changesets_Changeset
	runIdx := make([]int32, len(runs))
	for i, r := range runs {
		dateMs := fallbackMs
		if !r.Date.IsZero() {
			dateMs = r.Date.UnixMilli()
		}
		k := key{r.Revision, r.Author, dateMs}
		if j, ok := idxByKey[k]; ok {
			runIdx[i] = j
			continue
		}
		j := int32(len(entries))
		entries = append(entries, &pb.Changesets_Changeset{
			Revision: r.Revision,
			Author:   r.Author,
			Date:     dateMs,
		})
		idxByKey[k] = j
		runIdx[i] = j
	}

	// Expand runs across every line. runs are assumed sorted by StartLine.
	indexByLine := make([]int32, lineCount)
	pos := 0
	for line := 1; line <= lineCount; line++ {
		for pos+1 < len(runs) && int(runs[pos+1].StartLine) <= line {
			pos++
		}
		indexByLine[line-1] = runIdx[pos]
	}

	return &pb.Changesets{
		ComponentRef:         compRef,
		Changeset:            entries,
		ChangesetIndexByLine: indexByLine,
	}
}

// BuildDefaultChangesets creates a Changesets message for a component with
// lineCount lines, all attributed to a single date. Use BackdateChangesets
// to rewrite these with per-issue dates afterward.
func BuildDefaultChangesets(compRef int32, lineCount int, date time.Time) *pb.Changesets {
	dateMs := date.UnixMilli()
	cs := &pb.Changesets{
		ComponentRef: compRef,
		Changeset: []*pb.Changesets_Changeset{{
			Revision: "migration-initial",
			Author:   stubAuthor,
			Date:     dateMs,
		}},
		ChangesetIndexByLine: make([]int32, lineCount),
	}
	return cs
}

// mapSeverity converts a string severity to its protobuf enum value.
func mapSeverity(s string) pb.Severity {
	switch strings.ToUpper(s) {
	case "INFO":
		return pb.Severity_INFO
	case "MINOR":
		return pb.Severity_MINOR
	case "MAJOR":
		return pb.Severity_MAJOR
	case "CRITICAL":
		return pb.Severity_CRITICAL
	case "BLOCKER":
		return pb.Severity_BLOCKER
	default:
		return pb.Severity_UNSET_SEVERITY
	}
}

// mapIssueType converts a string issue type to its protobuf enum value.
func mapIssueType(t string) pb.IssueType {
	switch strings.ToUpper(t) {
	case "CODE_SMELL":
		return pb.IssueType_CODE_SMELL
	case "BUG":
		return pb.IssueType_BUG
	case "VULNERABILITY":
		return pb.IssueType_VULNERABILITY
	case "SECURITY_HOTSPOT":
		return pb.IssueType_SECURITY_HOTSPOT
	default:
		return pb.IssueType_ISSUE_TYPE_UNSET
	}
}

// sanitizeLanguage normalizes language identifiers.
func sanitizeLanguage(lang string) string {
	return strings.ToLower(strings.TrimSpace(lang))
}

// buildMeasureValue creates a Measure with the appropriate typed value.
func buildMeasureValue(metricKey, value string) *pb.Measure {
	m := &pb.Measure{MetricKey: metricKey}

	switch {
	case value == "true" || value == "false":
		m.Value = &pb.Measure_BooleanValue{BooleanValue: &pb.Measure_BoolValue{Value: value == "true"}}
	case isInt(value):
		v, _ := strconv.ParseInt(value, 10, 32)
		m.Value = &pb.Measure_IntValue_{IntValue: &pb.Measure_IntValue{Value: int32(v)}}
	case isFloat(value):
		v, _ := strconv.ParseFloat(value, 64)
		m.Value = &pb.Measure_DoubleValue_{DoubleValue: &pb.Measure_DoubleValue{Value: v}}
	default:
		m.Value = &pb.Measure_StringValue_{StringValue: &pb.Measure_StringValue{Value: value}}
	}
	return m
}

func isInt(s string) bool {
	_, err := strconv.ParseInt(s, 10, 64)
	return err == nil
}

func isFloat(s string) bool {
	_, err := strconv.ParseFloat(s, 64)
	return err == nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// fallback to timestamp-based ID
		return fmt.Sprintf("migration-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
