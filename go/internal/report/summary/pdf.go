// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package summary

import (
	"bytes"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-pdf/fpdf"
	"github.com/sonar-solutions/sonar-migration-tool/internal/migrate"
	"github.com/sonar-solutions/sonar-migration-tool/internal/version"
)

// sectionsSortedByName lists section names whose unified table should be
// sorted alphabetically by the Name column rather than grouped by outcome.
var sectionsSortedByName = map[string]bool{
	"Quality Gates":   true,
	"Groups":          true,
	"Portfolios":      true,
	"Projects":        true,
	"Global Settings": true,
}

// Color constants for the PDF report.
//
// Issue #167 introduced the Sonar-branded palette below. The legacy
// "Med/Dark Blue" names are aliased to the new Sonar colours rather
// than removed so the (many) existing callers keep compiling without
// per-call rewrites. Status colours (green/yellow/amber/red/grey) are
// unchanged — they convey outcome semantics, not branding.
var (
	// Sonar brand palette (issue #167).
	colorSonarBlue   = [3]int{0x12, 0x6e, 0xd3} // #126ed3 — primary brand, table & summary headers
	colorSonarPageBg = [3]int{0xf4, 0xf6, 0xf8} // #f4f6f8 — page background (#734 re-skin)
	colorSonarInk    = [3]int{0x0a, 0x0a, 0x0a} // #0a0a0a — body / heading text
	colorSonarRed    = [3]int{0xd3, 0x12, 0x1d} // #d3121d — Sonar logo red, emphasis accent
	colorSonarRule   = [3]int{0xd8, 0xdc, 0xe3} // #d8dce3 — header / footer divider lines
	colorSonarGrey   = [3]int{0x9e, 0x9e, 0x9e} // #9e9e9e — table cell borders

	// Aliases retained for compatibility with existing rendering code.
	// Anything currently using colorDarkBlue / colorMedBlue picks up
	// the Sonar primary; legacy "off-white" alternation stays.
	colorDarkBlue  = colorSonarBlue
	colorMedBlue   = colorSonarBlue
	colorLightGray = [3]int{245, 245, 245}
	colorWhite     = [3]int{255, 255, 255}
	colorBlack     = colorSonarInk

	// Outcome colours.
	colorGreen    = [3]int{34, 139, 34}
	colorYellow   = [3]int{180, 150, 0} // near-perfect (issue #224 yellow status)
	colorRed      = [3]int{200, 0, 0}
	colorAmber    = [3]int{200, 110, 0} // partial migration (issue #224 orange status)
	colorDarkGray = [3]int{90, 90, 90}
)

// Skip reason display order and labels.
var skipReasonOrder = []struct {
	Reason string
	Label  string
}{
	{SkipReasonOrgSkipped, "Organization skipped"},
	{SkipReasonBuiltIn, "Built-in"},
	{SkipReasonUnused, "Unused"},
	{SkipReasonEmpty, "Empty (no projects)"},
	{"", "Other"},
	// Settings absent from SQC's own catalog, discovered at run time.
	{SkipReasonNotOnSQC, "Not in SonarQube Cloud's settings catalog"},
	// SQS-only settings appear last so the section ends with the
	// "not applicable on SQC" notes — one row per such setting,
	// no Organization (issue #200).
	{SkipReasonSQSOnly, "Not applicable on SonarQube cloud"},
	// Default-value settings (#244) — one row per setting in the
	// SQS list_definitions catalog that was left untouched on the
	// source. Rendered after SQS-only so the catalog inventory
	// trails the "needs attention" rows.
	{SkipReasonDefaultValue, "Left at default value on SonarQube Server"},
}

// Outcome labels used in the unified per-section table. The migration-
// outcome wording deliberately avoids "Perfect"/"Near Perfect" (issue #426,
// legal): the green/yellow/orange colours are unchanged, only the text.
const (
	outcomeSuccess     = "Full Migration"
	outcomeNearPerfect = "Near Full Migration"
	outcomePartial     = "Partial Migration"
	outcomeFailed      = "Failed"
	// outcomeExpected covers requests SonarQube Cloud refused for a
	// reason the migration is content with: the entity already exists, or
	// the value is one Cloud will never accept. These were reported as
	// failures, which made a second run into the same organization look
	// worse than the first while migrating exactly as well.
	outcomeExpected = "No Action Needed"
	outcomeSkipped  = "Skipped"
)

const (
	pdfLogoFooterKey = "sonar-logo-footer"
	pdfWillBeApplied = "will be applied"
	pdfScanDelimiter = "|scan:"
)

// RenderPDF builds a PDF document from the migration summary and returns the bytes.
func RenderPDF(summary *MigrationSummary) ([]byte, error) {
	pdf := fpdf.New("P", "mm", "Letter", "")
	pdf.SetAutoPageBreak(true, 20)

	registerUnicodeFont(pdf)
	registerLogoImages(pdf)

	// Sonar grey cell borders for every CellFormat / Rect call in the
	// document (#167). SetDrawColor is sticky in fpdf, so setting it
	// once at document creation suffices — individual renderers only
	// need to override it if they want a non-Sonar-grey border.
	pdf.SetDrawColor(colorSonarGrey[0], colorSonarGrey[1], colorSonarGrey[2])

	// Body content on every page starts below the header band so the
	// table top borders don't collide with the Sonar logo. headerBandH
	// gives ~4mm of breathing room past the rasterised logo height
	// (9.5mm scaled) plus the band's top inset.
	pdf.SetTopMargin(headerBandH)

	pdf.SetHeaderFuncMode(func() {
		addPageHeader(pdf, summary.RunID, summary.GeneratedAt, version.Version)
	}, true)
	pdf.SetFooterFunc(func() {
		addPageFooter(pdf)
	})

	pdf.AddPage()
	renderTitlePage(pdf, summary)

	if summary.RateLimit != nil {
		renderRateLimitWarning(pdf, summary.RateLimit)
	}

	if summary.ProjectKeys != nil {
		renderProjectKeyWarning(pdf, summary.ProjectKeys)
	}

	for _, section := range summary.Sections {
		if summary.OmitSections[section.Name] {
			continue
		}
		renderSection(pdf, section, summary.Predictive)
	}

	renderLimitations(pdf, summary.Limitations, summary.Predictive)

	// Runtime telemetry sections (#240+). Each renderer no-ops when its
	// input is empty / zero, so predictive reports — which never populate
	// these fields — are completely unaffected. Rendered in this fixed
	// order after the limitations section.
	renderRunMetadata(pdf, summary)
	renderBottlenecks(pdf, summary)
	renderFailureLedger(pdf, summary)
	renderWarningsLedger(pdf, summary)
	renderBranchProjectData(pdf, summary)

	var buf bytes.Buffer
	if err := pdf.Output(&buf); err != nil {
		return nil, fmt.Errorf("generating PDF: %w", err)
	}
	return buf.Bytes(), nil
}

// renderLimitations writes the "Migration limitations" section at the
// very end of the report (issue #154). Each entry is rendered as a
// single bulleted line. No-op when the list is empty so reports for
// instances without any limitation stay clean.
func renderLimitations(pdf *fpdf.Fpdf, limitations []string, predictive bool) {
	if len(limitations) == 0 {
		return
	}
	pdf.Ln(8)
	checkPageBreak(pdf, 30)

	setColor(pdf, colorSonarBlue)
	pdf.SetFont(pdfFontFamilyHeading, "B", 14)
	pdf.CellFormat(0, 10, "Migration limitations", "", 1, "L", false, 0, "")

	setColor(pdf, colorBlack)
	pdf.SetFont(pdfFontFamilyBody, "", 9)
	for _, line := range limitations {
		// MultiCell so long messages wrap instead of running off
		// the edge. Bullet prefix mirrors the visual treatment used
		// by other free-text sections.
		pdf.MultiCell(0, 5, "• "+sanitizeForPDF(toPredictiveTense(line, predictive)), "", "L", false)
	}
}

// registerUnicodeFont registers every embedded TTF (NotoSans, Lora,
// Inter) so SetFont(<family>, ...) can switch families per usage:
// Lora for headings (#167), Inter for body cells (#167), NotoSans as
// the Unicode-coverage fallback for legacy callers and any string the
// Sonar-branded fonts can't render. Embedded once at PDF creation so
// the per-cell SetFont calls don't repay registration cost.
func registerUnicodeFont(pdf *fpdf.Fpdf) {
	pdf.AddUTF8FontFromBytes(pdfFontFamily, "", notoSansRegular)
	pdf.AddUTF8FontFromBytes(pdfFontFamily, "B", notoSansBold)
	pdf.AddUTF8FontFromBytes(pdfFontFamilyHeading, "", loraRegular)
	pdf.AddUTF8FontFromBytes(pdfFontFamilyHeading, "B", loraBold)
	pdf.AddUTF8FontFromBytes(pdfFontFamilyMono, "", spaceMonoRegular)
	pdf.AddUTF8FontFromBytes(pdfFontFamilyBody, "", interRegular)
	pdf.AddUTF8FontFromBytes(pdfFontFamilyBody, "B", interBold)
}

// registerLogoImages registers the embedded Sonar logo PNGs with fpdf
// under fixed names so the header/footer functions can stamp them on
// every page via pdf.ImageOptions(name, ...). Registration is
// idempotent within an fpdf document, but we still call it once at
// document creation to keep first-page rendering free of an extra
// allocation.
func registerLogoImages(pdf *fpdf.Fpdf) {
	pdf.RegisterImageOptionsReader("sonar-logo-header",
		fpdf.ImageOptions{ImageType: "PNG", ReadDpi: false},
		bytes.NewReader(sonarLogoHeader))
	pdf.RegisterImageOptionsReader(pdfLogoFooterKey,
		fpdf.ImageOptions{ImageType: "PNG", ReadDpi: false},
		bytes.NewReader(sonarLogoFooter))
}

// pageMarginLeft / pageMarginRight mirror fpdf's default Letter margins
// so the header / footer logos and bands line up with the table edges.
const (
	pageMarginLeft  = 10.0
	pageMarginRight = 10.0
	// Header logo footprint. The upstream Sonar wordmark is 1010×320,
	// which we scale to a width of 30mm here — height auto-scales via
	// pdf.ImageOptions's h=0 convention. Used on page 1 only.
	headerLogoWidth = 30.0
	// From page 2 onward the header carries the small standalone Sonar
	// glyph (77×78) instead of the full wordmark — keeps the band low
	// and leaves room on the right for the run id + timestamp.
	headerGlyphWidth = 8.0
	// Footer logo footprint. The standalone Sonar glyph is 77×78 so
	// we keep it small; the footer height accommodates the glyph plus
	// the page-number text on the same band.
	footerLogoWidth = 7.0
	footerBandH     = 12.0
	// headerBandH is the vertical space reserved above the body on
	// every page so tables / banners never collide with the page
	// header. Generous on page 1 (where the wordmark dominates) and
	// already-comfortable for subsequent pages where only the small
	// glyph + run id sit in the band.
	headerBandH = 22.0
)

// addPageHeader stamps a Sonar-branded band at the top of every page
// (#167). Page 1 carries the full Sonar wordmark, mirroring the title
// page mockup; pages 2+ switch to the standalone Sonar glyph on the
// left with the Run ID and generation timestamp right-aligned, both in
// small Inter so the band stays a single visual line.
func addPageHeader(pdf *fpdf.Fpdf, runID string, generatedAt time.Time, toolVersion string) {
	pageW, pageH := pdf.GetPageSize()

	// Page background (#734): every page is painted with the Sonar
	// off-white before any content so tables sit on it like cards.
	setFillColor(pdf, colorSonarPageBg)
	pdf.Rect(0, 0, pageW, pageH, "F")

	rightW := pageW - 2*pageMarginRight
	pdf.SetFont(pdfFontFamilyMono, "", 7)
	setColor(pdf, colorDarkGray)

	if pdf.PageNo() == 1 {
		pdf.ImageOptions("sonar-logo-header", pageMarginLeft, 6,
			headerLogoWidth, 0, false,
			fpdf.ImageOptions{ImageType: "PNG"}, 0, "")
		pdf.SetXY(pageMarginLeft, 8)
		pdf.CellFormat(rightW, 4, "Migration report | SonarQube Server to Cloud | Tool "+toolVersion, "", 0, "R", false, 0, "")
		setColor(pdf, colorBlack)
		pdf.SetY(headerBandH)
		return
	}

	// Page 2+ header: small Sonar glyph left, monospace breadcrumb with
	// Run ID + timestamp right.
	glyphY := 6.0
	pdf.ImageOptions(pdfLogoFooterKey, pageMarginLeft, glyphY,
		headerGlyphWidth, 0, false,
		fpdf.ImageOptions{ImageType: "PNG"}, 0, "")

	rightText := fmt.Sprintf("Run ID: %s | Generated: %s | Tool %s",
		runID, generatedAt.Format(dateTimeLayout), toolVersion)
	pdf.SetXY(pageMarginLeft, glyphY+(headerGlyphWidth-4)/2)
	pdf.CellFormat(rightW, 4, rightText, "", 0, "R", false, 0, "")
	setColor(pdf, colorBlack)

	pdf.SetY(headerBandH)
}

// addPageFooter renders the Sonar footer (#734): a thin divider rule,
// the Sonar glyph with "Confidential - ©<year>, SonarSource Sàrl" on the
// left and the bare page number on the right, in Inter 8pt on the page
// background.
func addPageFooter(pdf *fpdf.Fpdf) {
	pageW, pageH := pdf.GetPageSize()
	bandY := pageH - footerBandH - 2

	pdf.SetDrawColor(colorSonarRule[0], colorSonarRule[1], colorSonarRule[2])
	pdf.Line(0, bandY, pageW, bandY)
	// Restore the document-wide Sonar grey for table borders (sticky).
	pdf.SetDrawColor(colorSonarGrey[0], colorSonarGrey[1], colorSonarGrey[2])

	glyphY := bandY + (footerBandH-footerLogoWidth)/2
	pdf.ImageOptions(pdfLogoFooterKey, pageMarginLeft, glyphY,
		footerLogoWidth, 0, false,
		fpdf.ImageOptions{ImageType: "PNG"}, 0, "")

	pdf.SetFont(pdfFontFamilyBody, "", 8)
	setColor(pdf, colorBlack)
	copyText := fmt.Sprintf("Confidential - ©%d, SonarSource Sàrl", time.Now().Year())
	textW := pageW - 2*pageMarginLeft - footerLogoWidth - 4
	pdf.SetXY(pageMarginLeft+footerLogoWidth+4, bandY+(footerBandH-5)/2)
	pdf.CellFormat(textW/2, 5, copyText, "", 0, "L", false, 0, "")

	pdf.SetXY(pageW/2, bandY+(footerBandH-5)/2)
	pdf.CellFormat(pageW/2-pageMarginRight, 5,
		fmt.Sprintf("%d", pdf.PageNo()), "", 0, "R", false, 0, "")
}

// renderTitleBanner draws the report title (#734): left-aligned Lora Bold
// on the page background with the last word in Sonar blue, matching the
// new Sonar slide/datasheet look. Predictive variant: "SonarQube
// Migration" + underlined blue "Predictive" + "Report"; actual variant:
// "SonarQube Migration" + blue "Report".
func renderTitleBanner(pdf *fpdf.Fpdf, predictive bool) {
	const fontSize = 22.0
	const bannerH = 18.0
	const lineH = 12.0

	y := pdf.GetY()
	pdf.SetXY(pageMarginLeft, y+(bannerH-lineH)/2)

	write := func(style string, c [3]int, text string) {
		pdf.SetFont(pdfFontFamilyHeading, style, fontSize)
		setColor(pdf, c)
		pdf.Write(lineH, text)
	}
	write("B", colorBlack, "SonarQube Migration ")
	if predictive {
		write("BU", colorSonarBlue, "Predictive")
		write("B", colorBlack, " Report")
	} else {
		write("B", colorSonarBlue, "Report")
	}
	setColor(pdf, colorBlack)
	pdf.SetY(y + bannerH)
}

func renderTitlePage(pdf *fpdf.Fpdf, summary *MigrationSummary) {
	pdf.SetY(28)
	renderTitleBanner(pdf, summary.Predictive)
	pdf.Ln(6)

	setColor(pdf, colorBlack)
	pdf.SetFont(pdfFontFamilyBody, "", 11)
	pdf.CellFormat(0, 7, "Run ID: "+summary.RunID, "", 1, "L", false, 0, "")
	pdf.CellFormat(0, 7, "Generated: "+summary.GeneratedAt.Format(dateTimeLayout), "", 1, "L", false, 0, "")
	if len(summary.Runs) > 0 {
		pdf.CellFormat(0, 7, fmt.Sprintf("Cumulative over %d migration runs", len(summary.Runs)), "", 1, "L", false, 0, "")
	}
	pdf.Ln(8)

	renderExecutiveSummary(pdf, summary.Sections, summary.OmitSections)
}

// renderExecutiveSummary renders the six-column summary table at the top of
// the report: Objects | Full Migration | Near Full Migration | Partial
// Migration | Failed | Skipped. The five status buckets follow the
// green/yellow/orange/red/grey taxonomy defined in issues #224 and #227;
// colours are conveyed by the count cells. Sections present in `omit` are
// skipped entirely (predictive reports omit "Global Settings", #235).
func renderExecutiveSummary(pdf *fpdf.Fpdf, sections []Section, omit map[string]bool) {
	headers := []string{"Objects", outcomeSuccess, outcomeNearPerfect, outcomePartial,
		outcomeFailed, outcomeExpected, outcomeSkipped}
	// Six count columns inside the same 195mm the five used to occupy —
	// Letter portrait at the default 10mm margins leaves no more than
	// that, so the No Action Needed column is paid for by narrowing the
	// rest rather than by running off the page.
	const (
		objectsWidth = 39.0
		countWidth   = 26.0
	)
	widths := []float64{objectsWidth, countWidth, countWidth, countWidth,
		countWidth, countWidth, countWidth}

	// Header row — Lora Bold on the Sonar primary background (#167). Font
	// size 7 so the longest label ("Near Full Migration", ~24mm at 7pt) fits
	// the narrowed 26mm count columns (#426).
	pdf.SetDrawColor(colorSonarGrey[0], colorSonarGrey[1], colorSonarGrey[2])
	setFillColor(pdf, colorSonarBlue)
	pdf.SetTextColor(255, 255, 255)
	pdf.SetFont(pdfFontFamilyHeading, "B", 7)
	for i, h := range headers {
		align := "C"
		if i == 0 {
			align = "L"
		}
		pdf.CellFormat(widths[i], 8, h, "1", 0, align, true, 0, "")
	}
	pdf.Ln(-1)

	// Body rows — Inter for readable counts.
	pdf.SetFont(pdfFontFamilyBody, "", 10)
	var totalPerfect, totalYellow, totalOrange, totalRed, totalExpected, totalGrey int
	rowIdx := 0
	for _, sec := range sections {
		if omit[sec.Name] {
			continue
		}
		perfect := len(sec.Succeeded)
		yellow := len(sec.NearPerfect)
		orange := len(sec.Partial)
		// Only actionable failures are counted red; the expected
		// refusals get their own neutral column.
		actionable, expectedItems := sec.SplitFailed()
		red := len(actionable)
		expected := len(expectedItems)
		grey := len(sec.Skipped)
		totalPerfect += perfect
		totalYellow += yellow
		totalOrange += orange
		totalRed += red
		totalExpected += expected
		totalGrey += grey

		if rowIdx%2 == 0 {
			setFillColor(pdf, colorLightGray)
		} else {
			setFillColor(pdf, colorWhite)
		}
		rowIdx++
		setColor(pdf, colorBlack)
		pdf.CellFormat(widths[0], 7, sec.Name, "1", 0, "L", true, 0, "")
		renderCountCell(pdf, widths[1], perfect, colorGreen)
		renderCountCell(pdf, widths[2], yellow, colorYellow)
		renderCountCell(pdf, widths[3], orange, colorAmber)
		renderCountCell(pdf, widths[4], red, colorRed)
		renderCountCell(pdf, widths[5], expected, colorDarkGray)
		renderCountCell(pdf, widths[6], grey, colorDarkGray)
		pdf.Ln(-1)
	}

	// Totals row — matches the header styling (Lora Bold on #126ed3).
	setFillColor(pdf, colorSonarBlue)
	pdf.SetTextColor(255, 255, 255)
	pdf.SetFont(pdfFontFamilyHeading, "B", 10)
	pdf.CellFormat(widths[0], 8, "Total", "1", 0, "L", true, 0, "")
	pdf.CellFormat(widths[1], 8, itoa(totalPerfect), "1", 0, "C", true, 0, "")
	pdf.CellFormat(widths[2], 8, itoa(totalYellow), "1", 0, "C", true, 0, "")
	pdf.CellFormat(widths[3], 8, itoa(totalOrange), "1", 0, "C", true, 0, "")
	pdf.CellFormat(widths[4], 8, itoa(totalRed), "1", 0, "C", true, 0, "")
	pdf.CellFormat(widths[5], 8, itoa(totalExpected), "1", 0, "C", true, 0, "")
	pdf.CellFormat(widths[6], 8, itoa(totalGrey), "1", 0, "C", true, 0, "")
	pdf.Ln(-1)
}

func renderCountCell(pdf *fpdf.Fpdf, w float64, count int, color [3]int) {
	if count > 0 {
		pdf.SetTextColor(color[0], color[1], color[2])
	} else {
		setColor(pdf, colorBlack)
	}
	pdf.CellFormat(w, 7, itoa(count), "1", 0, "C", true, 0, "")
}

func renderSection(pdf *fpdf.Fpdf, section Section, predictive bool) {
	total := len(section.Succeeded) + len(section.NearPerfect) + len(section.Partial) + len(section.Failed) + len(section.Skipped)
	if total == 0 {
		return
	}

	pdf.Ln(8)
	checkPageBreak(pdf, 30)

	// Section header — Lora Bold, Sonar primary (#167).
	setColor(pdf, colorSonarBlue)
	pdf.SetFont(pdfFontFamilyHeading, "B", 14)
	pdf.CellFormat(0, 10, section.Name, "", 1, "L", false, 0, "")

	setColor(pdf, colorBlack)
	pdf.SetFont(pdfFontFamilyBody, "", 9)
	// MultiCell so long count summaries — particularly Global Settings
	// where the skipped breakdown can reach 150+ chars — wrap onto a
	// second line instead of running off the right page edge.
	pdf.MultiCell(0, 5, sectionCountSummary(section), "", "L", false)
	pdf.Ln(2)

	renderUnifiedTable(pdf, section, predictive)
}

// unifiedRow is one row in the per-section unified table.
type unifiedRow struct {
	name     string
	language string // populated for Quality Profiles
	org      string
	outcome  string
	color    [3]int
	details  string
	// sourceKey is the source-side project key (issue #448), rendered
	// beneath the name in small bold text. Populated for Projects rows
	// only; empty for every other section.
	sourceKey string
}

// displayName returns the row's name as displayed in the Name column.
// For Quality Profiles rows (language != ""), it prefixes the language.
func (r unifiedRow) displayName() string {
	if r.language != "" {
		return r.language + " / " + r.name
	}
	return r.name
}

// nameCellMarkdown returns the Markdown Name-cell value: displayName(),
// plus — when a source key is present — a line break and the key wrapped
// in inline-bold markers, so mdDetail renders it as "**key**" below the
// name (issue #448), matching the Details column's target-project-key
// styling.
func (r unifiedRow) nameCellMarkdown() string {
	name := r.displayName()
	if r.sourceKey == "" {
		return name
	}
	return name + "\n" + inlineBoldStart + r.sourceKey + inlineBoldEnd
}

// sectionsWithoutOrganization lists sections rendered without an Organization
// column. Portfolios are created at the enterprise level, so an organization
// dimension is not meaningful.
var sectionsWithoutOrganization = map[string]bool{
	"Portfolios": true,
}

// renderUnifiedTable renders the per-section table:
//
//	Name | Organization | Outcome (colored) | Details
//
// For sections in sectionsWithoutOrganization (and for the predictive
// report, #240, where org mapping isn't meaningful), the Organization
// column is dropped — producing a 3-column table: Name | Outcome |
// Details.
func renderUnifiedTable(pdf *fpdf.Fpdf, section Section, predictive bool) {
	hideOrg := predictive || sectionsWithoutOrganization[section.Name]

	nameHeader := "Name"
	isGlobalSettings := section.Name == "Global Settings"
	if isGlobalSettings {
		nameHeader = "Setting Key"
	}
	// Predictive-only column re-proportioning: when the Organization
	// column is dropped (predict mode) the freed width was going to
	// the Name column, leaving huge whitespace next to short names
	// and crowding the Details column. Narrow Name to ~30mm and
	// spend the rest on Details so long Issues blocks wrap less
	// aggressively. Global Settings keeps its wider Name column for
	// long setting keys, and the actual-migrate layout is unchanged.
	headers := []string{nameHeader, "Organization", "Outcome", "Details"}
	var widths []float64
	switch {
	case isGlobalSettings && hideOrg:
		// Predictive Global Settings: narrower Setting Key, wider Details.
		widths = []float64{72, 30, 94}
	case isGlobalSettings:
		widths = []float64{55, 35, 30, 76}
	case predictive:
		// Predict always drops the Organization column.
		widths = []float64{60, 30, 106}
	case hideOrg:
		// Real-migrate Portfolios — narrower Name, wider Details.
		widths = []float64{63, 30, 103}
	default:
		// Real-migrate standard 4-column layout.
		widths = []float64{55, 35, 30, 76}
	}
	if hideOrg {
		headers = []string{nameHeader, "Outcome", "Details"}
	}

	renderTableHeader(pdf, headers, widths)

	rows := buildUnifiedRows(section, predictive)
	if section.Name == "Quality Profiles" {
		sort.SliceStable(rows, func(i, j int) bool {
			li, lj := strings.ToLower(rows[i].language), strings.ToLower(rows[j].language)
			if li != lj {
				return li < lj
			}
			return strings.ToLower(rows[i].name) < strings.ToLower(rows[j].name)
		})
	} else if sectionsSortedByName[section.Name] {
		sort.SliceStable(rows, func(i, j int) bool {
			return strings.ToLower(rows[i].name) < strings.ToLower(rows[j].name)
		})
	}

	// Single-line rows render at the original 6mm height; when the Details
	// text wraps, each extra line is set to a tighter 3.0mm so the row does
	// not balloon vertically. Multi-line details (typically metric mapping
	// notes) also drop to a smaller 6pt font so the per-line cost stays low.
	const (
		singleLineH = 6.0
		// wrappedLineH at 3.0mm was too tight for the 8pt body font
		// used in the Name column: descenders on g/p/y/j were clipped
		// for long wrapping setting keys (issue #207, example
		// sonar.java.ignoreUnnamedModuleForSplitPackage). 4.0mm gives
		// 8pt enough leading while staying readable for the 6pt
		// multi-line details column.
		wrappedLineH      = 4.0
		bodyFontSize      = 8.0
		multiLineFontSize = 6.0
	)
	// Body cells render in Inter per #167; the Outcome bold and
	// per-row Details inherit the family unless overridden.
	pdf.SetFont(pdfFontFamilyBody, "", bodyFontSize)
	// All sections word-wrap the Name column now (#226 follow-up).
	// Long object names / QP names / setting keys overflow the
	// narrowed Name column otherwise; wrapping keeps the value fully
	// visible at the cost of taller rows.
	wrapName := true
	for i, row := range rows {
		// Compute wrapped line count for the Details column so the whole row
		// (Name, Organization, Outcome) can match that height. SplitLines
		// already accounts for the cell's internal margin.
		detailsText := sanitizeForPDF(row.details)
		detailsCol := len(widths) - 1
		multiLine := strings.Contains(detailsText, "\n")
		_ = multiLine // retained for clarity; details now always use the smaller font
		// Always render the Details column at the smaller (6pt) font —
		// it carries info-dense notes that benefit from more density
		// alongside the 8pt Name and Outcome columns. Applies to both
		// the real-migrate and predictive reports.
		detailsFontSize := multiLineFontSize
		pdf.SetFont(pdfFontFamilyBody, "", detailsFontSize)
		// Use the same width-aware wrap that drawDetailsCell uses at
		// render time, so the row height matches the actual line
		// count. wrapInlineBoldLines handles plain text and inline-
		// bold spans uniformly, and crucially hard-breaks tokens
		// wider than the cell (long SonarCloud project keys, #345).
		const detailsCellPad = 1.0
		detailsLineCount := len(wrapInlineBoldLines(pdf, detailsText, widths[detailsCol]-detailsCellPad, detailsFontSize))
		pdf.SetFont(pdfFontFamilyBody, "", bodyFontSize)
		if detailsLineCount < 1 {
			detailsLineCount = 1
		}
		// If the Name column word-wraps, compute its line count too
		// and take the max so the row is tall enough for either side.
		// Sanitize astral-plane runes (emoji, etc.) BEFORE measuring
		// or rendering — the wrap path uses pdf.SplitLines / MultiCell
		// directly without going through truncate(), which was the
		// previous sanitizer entry point for the Name column.
		nameText := sanitizeForPDF(row.displayName())
		nameLines, keyLines, nameLineCount := computeNameCellLines(pdf, row, nameText, widths[0], bodyFontSize, multiLineFontSize, wrapName)
		lineCount := detailsLineCount
		if nameLineCount > lineCount {
			lineCount = nameLineCount
		}
		var lineH, rowHeight float64
		if lineCount == 1 {
			lineH = singleLineH
			rowHeight = singleLineH
		} else {
			lineH = wrappedLineH
			rowHeight = float64(lineCount) * wrappedLineH
		}

		checkPageBreak(pdf, rowHeight)
		// Capture the row's start position so we can explicitly
		// advance to the next row after drawing all columns. The
		// original code relied on the trailing MultiCell auto-
		// advancing the cursor; drawWrappedCell deliberately does
		// not (it stays flush right of its own cell so the caller
		// can place the next column), so we restore the X+Y here.
		rowStartX := pdf.GetX()
		rowStartY := pdf.GetY()
		if i%2 == 0 {
			setFillColor(pdf, colorLightGray)
		} else {
			setFillColor(pdf, colorWhite)
		}
		// Name (+ Organization, when present) in black on alternating background.
		setColor(pdf, colorBlack)
		col := 0
		nameLimit := 36
		if hideOrg {
			nameLimit = 60
		}
		if wrapName {
			// Render the Name column as one CellFormat per row-line
			// so the cell ALWAYS fills the full row height — issue
			// #207. MultiCell with trailing-newline padding does not
			// produce extra empty rows on this fpdf fork, which left
			// the Name cell short when detailsLineCount exceeded
			// nameLineCount (cells looked uneven) and additionally
			// clipped descenders when nameLineCount matched (the per-
			// line height of 3mm was too tight for 8pt body). Drawing
			// one cell per line at the row's lineH gives consistent
			// height AND room for descenders. drawNameCell additionally
			// renders any trailing keyLines (the source project key,
			// #448) in a smaller bold font beneath the name lines.
			drawNameCell(pdf, widths[col], lineH, lineCount, nameCellContent{
				nameLines: nameLines, keyLines: keyLines,
				nameFontSize: bodyFontSize, keyFontSize: multiLineFontSize,
			})
		} else {
			pdf.CellFormat(widths[col], rowHeight, truncate(nameText, nameLimit), "1", 0, "L", true, 0, "")
		}
		col++
		if !hideOrg {
			pdf.CellFormat(widths[col], rowHeight, truncate(row.org, 24), "1", 0, "L", true, 0, "")
			col++
		}
		// Outcome cell in its color, bold (Inter Bold per #167).
		setColor(pdf, row.color)
		pdf.SetFont(pdfFontFamilyBody, "B", 8)
		pdf.CellFormat(widths[col], rowHeight, row.outcome, "1", 0, "C", true, 0, "")
		col++
		// Details in black, regular — MultiCell wraps long text across lines
		// rather than truncating. lineH is per-line so the cell ends up at
		// rowHeight, matching the row. Multi-line details drop to a smaller
		// font so a long metric-mapping block doesn't visually dominate the
		// table.
		setColor(pdf, colorBlack)
		pdf.SetFont(pdfFontFamilyBody, "", detailsFontSize)
		// Render Details with the same explicit per-line approach as
		// Name so the cell always reaches rowHeight. drawDetailsCell
		// falls through to drawWrappedCell when no inline bold markers
		// are present and otherwise renders the row by hand so it can
		// switch fonts mid-line. Issue #207 / Olivier's "New Project
		// Key: <key>" follow-up.
		drawDetailsCell(pdf, widths[col], lineH, lineCount, detailsText, detailsFontSize)
		pdf.SetFont(pdfFontFamilyBody, "", bodyFontSize)
		// Advance to the next row. drawWrappedCell leaves the cursor
		// flush right of the cell at the row's start Y; explicitly
		// move to (rowStartX, rowStartY + rowHeight) so the next
		// iteration's GetXY() reports the correct position.
		pdf.SetXY(rowStartX, rowStartY+rowHeight)
	}
}

// computeNameCellLines wraps a row's name text (and, when wrapName is
// true and the row carries a source project key, the key text too —
// issue #448) to colWidth, returning the two line groups plus their
// combined count for row-height sizing. The key is measured in the
// bold/smaller key font, restoring bodyFontSize before returning.
// Pulled out of renderUnifiedTable's per-row loop to keep that
// function's branching from growing with the #448 addition.
func computeNameCellLines(pdf *fpdf.Fpdf, row unifiedRow, nameText string, colWidth, bodyFontSize, keyFontSize float64, wrapName bool) (nameLines, keyLines [][]byte, lineCount int) {
	if !wrapName {
		return nil, nil, 1
	}
	nameLines = pdf.SplitLines([]byte(nameText), colWidth)
	lineCount = len(nameLines)
	if lineCount < 1 {
		lineCount = 1
	}
	if row.sourceKey == "" {
		return nameLines, nil, lineCount
	}
	// Source project key: rendered on its own line(s) beneath the
	// name, in the same smaller bold styling the Details column uses
	// for the target project key.
	pdf.SetFont(pdfFontFamilyBody, "B", keyFontSize)
	keyLines = pdf.SplitLines([]byte(sanitizeForPDF(row.sourceKey)), colWidth)
	pdf.SetFont(pdfFontFamilyBody, "", bodyFontSize)
	return nameLines, keyLines, lineCount + len(keyLines)
}

// drawDetailsCell renders the Details column for a unified-table row.
// It always wraps via wrapInlineBoldLines — that path's width-aware
// wrap (#302) handles both inline-bold spans AND the hard-break-at-
// runes fallback that long tokens need to stay inside the cell.
// The previous no-marker shortcut delegated to gofpdf's
// pdf.SplitLines, which only wraps at whitespace and let long
// SonarCloud project keys in Failed / Skipped rows overflow into
// the next row's first column (#345).
//
// Width-aware wrap matters because pdf.Write — the only fpdf helper
// that lets us flip font style mid-line — wraps at the *page* right
// margin, not the cell's right edge. A long bold value would
// otherwise overflow and "wrap" by continuing at the page's LEFT
// margin, splashing into the next row's leftmost column (#302).
func drawDetailsCell(pdf *fpdf.Fpdf, w, lineH float64, lineCount int, text string, fontSize float64) {
	x, y := pdf.GetXY()
	rowH := lineH * float64(lineCount)
	// Fill background + draw outer border in one Rect call. SetFillColor
	// and SetDrawColor are sticky and already match the row's expected
	// styling at this point.
	pdf.Rect(x, y, w, rowH, "FD")

	const leftPad = 1.0
	cellWidth := w - leftPad
	phys := wrapInlineBoldLines(pdf, text, cellWidth, fontSize)
	for i, segs := range phys {
		if i >= lineCount {
			break
		}
		pdf.SetXY(x+leftPad, y+float64(i)*lineH)
		writeInlineBoldLine(pdf, segs, lineH, fontSize)
	}
	pdf.SetXY(x+w, y)
}

// styledSeg is a contiguous run of characters that all share the
// same font style (regular or bold). A single physical line of a
// details cell is a slice of styledSegs in left-to-right order.
type styledSeg struct {
	text string
	bold bool
}

// splitStyledLine turns a logical line (no embedded newlines) into
// styled segments by tokenising on inlineBoldStart / inlineBoldEnd.
// Unclosed markers cause the rest of the line to render as bold so
// the operator's intent isn't lost on malformed input.
func splitStyledLine(line string) []styledSeg {
	var out []styledSeg
	parts := strings.Split(line, inlineBoldStart)
	if parts[0] != "" {
		out = append(out, styledSeg{text: parts[0], bold: false})
	}
	for _, p := range parts[1:] {
		idx := strings.Index(p, inlineBoldEnd)
		if idx < 0 {
			out = append(out, styledSeg{text: p, bold: true})
			continue
		}
		if idx > 0 {
			out = append(out, styledSeg{text: p[:idx], bold: true})
		}
		if rest := p[idx+len(inlineBoldEnd):]; rest != "" {
			out = append(out, styledSeg{text: rest, bold: false})
		}
	}
	return out
}

// tokenizeForWrap splits a segment of text into atomic break units.
// Words are kept together; whitespace and commas act as break points
// but stay attached to the preceding token so commas don't end up
// orphaned at the start of a wrapped line (most settings values are
// long CSVs with no whitespace — commas are the only natural break).
func tokenizeForWrap(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	var cur strings.Builder
	for _, r := range s {
		cur.WriteRune(r)
		if r == ' ' || r == '\t' || r == ',' {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// wrapInlineBoldLines wraps each newline-delimited logical line in
// `text` to fit within `cellWidth` mm, accounting for the different
// glyph widths of the regular and bold body fonts. Returns one slice
// of styledSegs per physical line, ready for writeInlineBoldLine to
// render. Pure measurement; no drawing.
func wrapInlineBoldLines(pdf *fpdf.Fpdf, text string, cellWidth, fontSize float64) [][]styledSeg {
	var out [][]styledSeg
	for _, logical := range strings.Split(text, "\n") {
		segs := splitStyledLine(logical)
		out = append(out, wrapOneLogicalLine(pdf, segs, cellWidth, fontSize)...)
	}
	return out
}

// wrapOneLogicalLine performs the greedy word-wrap for a single
// logical line's worth of styledSegs. Tokens that are wider than
// cellWidth on their own (rare, but possible for path-like values
// with no separators) are hard-broken at character boundaries.
func wrapOneLogicalLine(pdf *fpdf.Fpdf, segs []styledSeg, cellWidth, fontSize float64) [][]styledSeg {
	setStyle := func(bold bool) {
		if bold {
			pdf.SetFont(pdfFontFamilyBody, "B", fontSize)
		} else {
			pdf.SetFont(pdfFontFamilyBody, "", fontSize)
		}
	}

	var out [][]styledSeg
	var line []styledSeg
	var lineW float64

	appendToken := func(tok string, bold, isHardBreak bool) {
		if !isHardBreak && len(line) > 0 && line[len(line)-1].bold == bold {
			line[len(line)-1].text += tok
		} else {
			line = append(line, styledSeg{text: tok, bold: bold})
		}
	}
	flush := func() {
		if len(line) > 0 {
			out = append(out, line)
			line = nil
			lineW = 0
		}
	}

	for _, seg := range segs {
		setStyle(seg.bold)
		for _, tok := range tokenizeForWrap(seg.text) {
			tw := pdf.GetStringWidth(tok)
			// Token fits on the current line.
			if lineW+tw <= cellWidth {
				appendToken(tok, seg.bold, false)
				lineW += tw
				continue
			}
			// Token doesn't fit. Try wrapping to a new line first.
			if lineW > 0 {
				flush()
				if tw <= cellWidth {
					appendToken(tok, seg.bold, false)
					lineW += tw
					continue
				}
			}
			// Token alone is wider than the cell — hard-break at runes.
			for _, r := range tok {
				rs := string(r)
				rw := pdf.GetStringWidth(rs)
				if lineW+rw > cellWidth && lineW > 0 {
					flush()
				}
				appendToken(rs, seg.bold, false)
				lineW += rw
			}
		}
	}
	flush()
	// Empty logical line still occupies one physical line so a stray
	// "\n\n" in the source doesn't collapse to zero rows.
	if len(out) == 0 {
		out = append(out, nil)
	}
	return out
}

// writeInlineBoldLine renders one physical line's styled segments at
// the cursor's current (x, y). Caller is responsible for positioning
// the cursor (drawDetailsCell does this per line).
//
// Each segment is drawn via pdf.CellFormat with its measured width.
// Earlier versions used pdf.Write, which wraps at the *page* right
// margin: on the Details column (the rightmost, whose right edge
// hugs the page-right margin) a sub-millimetre rounding drift was
// enough to trip Write's wrap and continue the bold key at the
// page's *left* margin, splashing into the Name / Organization
// columns of the same visual row (#345). CellFormat takes an
// explicit width and never wraps, so the rendered glyphs stay
// inside the cell even when the line lands flush against the
// cellWidth that wrapInlineBoldLines measured.
func writeInlineBoldLine(pdf *fpdf.Fpdf, segs []styledSeg, lineH, fontSize float64) {
	for _, s := range segs {
		if s.bold {
			pdf.SetFont(pdfFontFamilyBody, "B", fontSize)
		} else {
			pdf.SetFont(pdfFontFamilyBody, "", fontSize)
		}
		if s.text == "" {
			continue
		}
		w := pdf.GetStringWidth(s.text)
		pdf.CellFormat(w, lineH, s.text, "", 0, "L", false, 0, "")
	}
}

// drawWrappedCell renders a wrapping table cell as `lineCount` stacked
// CellFormat rows so the cell's outer border ALWAYS reaches a height
// of lineCount*lineH, regardless of how many of those lines actually
// carry text. Trailing empty cells (when len(lines) < lineCount) are
// drawn with the same background fill as the text rows so the column
// reads as a single tall cell. Side borders are drawn on every row
// (L+R); the top is drawn on the first row, the bottom on the last,
// so the result is visually indistinguishable from a single bordered
// rectangle around all rows.
//
// After drawing, the cursor is left at (x+w, startY) — i.e. flush to
// the right of the cell at the row's top — so the caller can continue
// with CellFormat for the next column without an explicit SetXY.
func drawWrappedCell(pdf fpdfCell, w, lineH float64, lineCount int, lines [][]byte) {
	x, y := pdf.GetXY()
	for j := 0; j < lineCount; j++ {
		var text string
		if j < len(lines) {
			text = string(lines[j])
		}
		border := ""
		switch {
		case lineCount == 1:
			border = "1"
		case j == 0:
			border = "LRT"
		case j == lineCount-1:
			border = "LRB"
		default:
			border = "LR"
		}
		pdf.SetXY(x, y+float64(j)*lineH)
		pdf.CellFormat(w, lineH, text, border, 0, "L", true, 0, "")
	}
	pdf.SetXY(x+w, y)
}

// fpdfCell is the subset of fpdf.Fpdf used by drawWrappedCell. Defined
// as an interface so the helper can be unit-tested without spinning
// up a full PDF document.
type fpdfCell interface {
	GetXY() (float64, float64)
	SetXY(x, y float64)
	CellFormat(w, h float64, txtStr, borderStr string, ln int, alignStr string, fill bool, link int, linkStr string)
}

// fpdfStyledCell is fpdfCell plus SetFont, letting drawNameCell switch
// font style/size per line. *fpdf.Fpdf satisfies this implicitly; tests
// can supply a recorder instead of spinning up a full PDF document.
type fpdfStyledCell interface {
	fpdfCell
	SetFont(familyStr, styleStr string, size float64)
}

// nameCellContent groups the Name column's two font-styled line groups —
// the regular-font name lines and the trailing bold/smaller source-key
// lines (issue #448) — into one value so drawNameCell stays within the
// project's 7-parameter limit.
type nameCellContent struct {
	nameLines, keyLines       [][]byte
	nameFontSize, keyFontSize float64
}

// drawNameCell renders the Name column as one CellFormat per physical
// line, like drawWrappedCell, but content.keyLines render in a smaller
// bold font beneath the regular nameLines — the source project key
// line (issue #448), matching the target project key's bold styling in
// the Details column (drawDetailsCell). Restores the caller's font
// (regular, nameFontSize) before returning.
func drawNameCell(pdf fpdfStyledCell, w, lineH float64, lineCount int, content nameCellContent) {
	x, y := pdf.GetXY()
	for j := 0; j < lineCount; j++ {
		var text string
		bold := false
		fontSize := content.nameFontSize
		switch {
		case j < len(content.nameLines):
			text = string(content.nameLines[j])
		case j-len(content.nameLines) < len(content.keyLines):
			text = string(content.keyLines[j-len(content.nameLines)])
			bold = true
			fontSize = content.keyFontSize
		}
		border := ""
		switch {
		case lineCount == 1:
			border = "1"
		case j == 0:
			border = "LRT"
		case j == lineCount-1:
			border = "LRB"
		default:
			border = "LR"
		}
		style := ""
		if bold {
			style = "B"
		}
		pdf.SetFont(pdfFontFamilyBody, style, fontSize)
		pdf.SetXY(x, y+float64(j)*lineH)
		pdf.CellFormat(w, lineH, text, border, 0, "L", true, 0, "")
	}
	pdf.SetXY(x+w, y)
	pdf.SetFont(pdfFontFamilyBody, "", content.nameFontSize)
}

// buildUnifiedRows flattens the section's buckets into ordered rows:
// Succeeded → NearPerfect → Partial → Failed → Skipped (skipped grouped by
// reason order). Order mirrors the green → yellow → orange → red → grey
// taxonomy from issues #224 and #227.
//
// When predictive is true (#240), the Details column drops the
// synthetic predict:<task>:<org>:<name> cloud-id placeholder (those
// carry no useful information for prediction) and rewrites past-tense
// detail strings to the future tense (#167) so the predictive report
// reads as "will be …" while the actual report keeps "was …".
func buildUnifiedRows(section Section, predictive bool) []unifiedRow {
	var rows []unifiedRow

	successLabel := outcomeSuccess

	// Cloud-side internal ids (quality profile cloud_profile_key,
	// portfolio cloud id, group id, permission template id, etc.) are
	// opaque SQC identifiers — not user-facing and not actionable.
	// Strip them from the Details column for the sections where they
	// would otherwise dominate the cell. Permission Templates and
	// Groups added per Olivier's #167 follow-up (internal ids removed).
	hideCloudKey := section.Name == "Quality Profiles" ||
		section.Name == "Portfolios" ||
		section.Name == "Quality Gates" ||
		section.Name == "Permission Templates" ||
		section.Name == "Groups"
	// Projects gets a "New Project Key: <key>" label with the key in
	// inline bold. The bold markers survive into the PDF renderer where
	// drawDetailsCell switches font style mid-line.
	labelProjectKey := section.Name == "Projects"

	for _, item := range section.Succeeded {
		rows = append(rows, unifiedRow{
			name:      item.Name,
			language:  item.Language,
			org:       item.Organization,
			outcome:   successLabel,
			color:     colorGreen,
			details:   toPredictiveTense(successDetails(item, predictive, hideCloudKey, labelProjectKey), predictive),
			sourceKey: item.SourceKey,
		})
	}
	for _, item := range section.NearPerfect {
		name := item.Name
		if name == "" {
			name = "(unknown)"
		}
		rows = append(rows, unifiedRow{
			name:      name,
			language:  item.Language,
			org:       item.Organization,
			outcome:   outcomeNearPerfect,
			color:     colorYellow,
			details:   toPredictiveTense(partialDetails(item, predictive, hideCloudKey, labelProjectKey), predictive),
			sourceKey: item.SourceKey,
		})
	}
	for _, item := range section.Partial {
		name := item.Name
		if name == "" {
			name = "(unknown)"
		}
		rows = append(rows, unifiedRow{
			name:      name,
			language:  item.Language,
			org:       item.Organization,
			outcome:   outcomePartial,
			color:     colorAmber,
			details:   toPredictiveTense(partialDetails(item, predictive, hideCloudKey, labelProjectKey), predictive),
			sourceKey: item.SourceKey,
		})
	}
	for _, item := range section.Failed {
		// An expected refusal is rendered as such, in neutral grey
		// rather than red, so the row agrees with both the executive
		// summary's count and the "Why these failed" block that says no
		// action is needed for it.
		outcome, color := outcomeFailed, colorRed
		if !migrate.FailureClass(item.Cause).Actionable() {
			outcome, color = outcomeExpected, colorDarkGray
		}
		rows = append(rows, unifiedRow{
			name:      item.Name,
			language:  item.Language,
			org:       item.Organization,
			outcome:   outcome,
			color:     color,
			details:   toPredictiveTense(item.ErrorMessage, predictive),
			sourceKey: item.SourceKey,
		})
	}
	return append(rows, buildSkippedRows(section.Skipped, predictive)...)
}

// buildSkippedRows renders the Skipped bucket, grouped by SkipReason in
// skipReasonOrder.
//
// Items whose reason has no entry in that order still have to appear.
// Rendering only the known reasons dropped them from the table while the
// section header went on counting them, so a section announced "284
// skipped" above a table listing 274 — and the 10 missing rows were
// exactly the ones a reader had never seen before and would most want to
// look at.
func buildSkippedRows(skipped []EntityItem, predictive bool) []unifiedRow {
	groups := make(map[string][]EntityItem)
	for _, item := range skipped {
		groups[item.SkipReason] = append(groups[item.SkipReason], item)
	}

	rows := make([]unifiedRow, 0, len(skipped))
	emit := func(items []EntityItem) {
		for _, item := range items {
			rows = append(rows, unifiedRow{
				name:      item.Name,
				language:  item.Language,
				org:       item.Organization,
				outcome:   outcomeSkipped,
				color:     colorDarkGray,
				details:   toPredictiveTense(skippedDetails(item), predictive),
				sourceKey: item.SourceKey,
			})
		}
	}

	for _, entry := range skipReasonOrder {
		emit(groups[entry.Reason])
		delete(groups, entry.Reason)
	}
	for _, reason := range sortedSkipGroups(groups) {
		emit(groups[reason])
	}
	return rows
}

// sortedSkipGroups returns the non-empty group keys in a deterministic
// order so the rendered report is byte-stable.
func sortedSkipGroups(groups map[string][]EntityItem) []string {
	out := make([]string, 0, len(groups))
	for reason, items := range groups {
		if len(items) > 0 {
			out = append(out, reason)
		}
	}
	sort.Strings(out)
	return out
}

// toPredictiveTense rewrites past-tense / "Applied" / "Migrated" phrasing
// in a Detail string to the future tense when the report is being rendered
// in predictive mode (#167). Source strings throughout the migrate and
// predict packages stay in the natural "what happened" voice; this helper
// is the single point that switches them to "what will happen" so the
// predictive PDF reads consistently as a forward-looking forecast.
//
// Returns input unchanged when predictive=false. Replacements are ordered
// longest-first so multi-word phrases ("has been applied") win over
// single-word matches ("applied").
func toPredictiveTense(s string, predictive bool) string {
	if !predictive || s == "" {
		return s
	}
	type rule struct{ from, to string }
	rules := []rule{
		// Negative phrasing first so "will not be X" wins over the
		// generic "will be X" mapping. The order also catches "Were
		// not migrated" / "was not changed" idioms cleanly.
		{"was not ", "will not be "},
		{"were not ", "will not be "},
		// Multi-word phrases next.
		{"Has been applied", "Will be applied"},
		{"has been applied", pdfWillBeApplied},
		{"Have been applied", "Will be applied"},
		{"have been applied", pdfWillBeApplied},
		{"has been ", "will be "},
		{"have been ", "will be "},
		// #696 specific-analysis lines.
		{"Two analyses are migrated instead", "Two analyses will be migrated instead"},
		{"are migrated as near full migration", "will be migrated as near full migration"},
		{"was turned off", "will be turned off"},
		{"was turned on", "will be turned on"},
		{"was disabled", "will be disabled"},
		{"was enabled", "will be enabled"},
		{"was changed", "will be changed"},
		{"was applied", pdfWillBeApplied},
		{"was set", "will be set"},
		{"was migrated", "will be migrated"},
		{"were applied", pdfWillBeApplied},
		{"were migrated", "will be migrated"},
		{"were disabled", "will be disabled"},
		{"were enabled", "will be enabled"},
		// Sentence-leading verb forms emitted by the migrate task.
		// Order matters: "Applied to all projects" is for the legacy
		// form (no longer emitted but kept as a safety net); the
		// "Applied value=" rule covers the new format that always
		// carries the value summary.
		{"Applied to all projects", "Will be applied to all projects"},
		{"Applied value=", "Will be applied value="},
		{"Applied (", "Will be applied ("},
		{"Migrated to ", "Will be migrated to "},
		{"Combined ", "Will combine "},
		{"Mirrored ", "Will mirror "},
		{"mirroring ", "will mirror "},
		// Standalone "was" / "were" as a last-resort fallback.
		{" was ", " will be "},
		{" were ", " will be "},
	}
	out := s
	for _, r := range rules {
		out = strings.ReplaceAll(out, r.from, r.to)
	}
	return out
}

// Inline bold markers used by drawDetailsCell. Private-use Unicode so
// they never collide with real data, and they survive sanitizeForPDF
// (which only strips astral-plane runes). The markers wrap the bold
// portion: "regular text " + inlineBoldStart + "bold text" +
// inlineBoldEnd + " more regular text".
const (
	inlineBoldStart = migrate.InlineBoldStart
	inlineBoldEnd   = migrate.InlineBoldEnd
)

// successDetails formats the Details column for a Succeeded item.
// Projects may carry up to two trailing markers added by the
// collectors:
//   - |ncdFallback:<sqs_type> — issue #135, the SQS NCD type wasn't
//     supported at SonarCloud project scope; the project fell back
//     to the org default.
//   - |scan:<status> — issue #208 era, project-data import outcome.
//
// Both markers are split off and rendered on separate lines after
// the cloud key. When predictive is true (#240) the SYNTHETIC
// "predict:<task>:<org>:<name>" placeholder is suppressed — but any
// other Detail string (e.g. the #249 dbcleaner-branches transformation
// note) is kept verbatim so genuinely informative content reaches the
// report.
//
// When labelProjectKey is true (Projects section), the cloud key is
// rendered as "New Project Key: <key>" with <key> wrapped in inline
// bold markers so the PDF renderer can stress it. Other sections keep
// the bare cloud key as-is.
func successDetails(item EntityItem, predictive, hideCloudKey, labelProjectKey bool) string {
	cloudKey, scan, ncdFallback, syncStats, userPerms, srcPurged, branchLimit, noData, specificAnalysis := parseProjectDetailMarkers(item.Detail)
	if hideCloudKey || (predictive && strings.HasPrefix(cloudKey, "predict:")) {
		cloudKey = ""
	}
	parts := []string{}
	if cloudKey != "" {
		if labelProjectKey {
			parts = append(parts, "New Project Key: "+inlineBoldStart+cloudKey+inlineBoldEnd)
		} else {
			parts = append(parts, cloudKey)
		}
	}
	if ncdFallback != "" {
		parts = append(parts, fmt.Sprintf(
			"new code definition: %s on SonarQube Server is not supported at project scope on SonarQube Cloud — falling back to the org default",
			ncdFallback))
	}
	// #359 — anything project-data related is suppressed in the
	// predictive report (sync outcomes can't be predicted from the
	// pre-migration extract).
	state, reason := parseScanMarker(scan)
	dataSkipped := state == "skipped" || state == "failed"
	switch {
	case state == "noanalysis":
		// #432 — provisioned but never analyzed: the outcome is not degraded
		// and the project's settings still migrated. Surface the reason as an
		// informational note (no "migration skipped" framing).
		parts = append(parts, reason)
	case !predictive && dataSkipped:
		parts = append(parts, formatProjectDataSkipped(reason))
	}
	// pipeline synthesizes both hotspot and issue stats from the extract
	// (#323 / IssueSyncTally), so this line renders in both actual and
	// predictive reports; on predict every eligible item is assumed to
	// match, so the percentage is always 100%.
	if !dataSkipped && syncStats != "" {
		if line := renderSyncStatsLine(syncStats); line != "" {
			parts = append(parts, line)
		}
	}
	// #353 — render the "Permissions granted to N user(s) {have been,
	// will be} dropped in the migration" line. Shown in both actual
	// and predictive reports (verb tense differs); applies to any
	// section whose entity carries user-permission records (projects,
	// quality gates, quality profiles, permission templates).
	if line := renderDroppedUserPermsLine(userPerms, predictive); line != "" {
		parts = append(parts, line)
	}
	// #425 — branches whose source was purged on the source server are
	// migrated without their source (measures + issues only). Surface the
	// affected branches once per project, in both actual and predictive
	// reports.
	if line := renderBranchSourcePurgedLine(srcPurged); line != "" {
		parts = append(parts, line)
	}
	// #584 — this project has more long-lived branches than the migration's
	// hard cap; name the branches the cap dropped. Shown in both actual and
	// predictive reports, same as the other project-level notes above.
	if line := renderBranchLimitSkipLine(branchLimit); line != "" {
		parts = append(parts, line)
	}
	// #565 — branches not migrated because their data was purged on the
	// source. Same wording in actual and predictive reports.
	// #696 — branches whose specific-analysis new code is approximated.
	parts = appendNonEmpty(parts, renderBranchNoDataLine(noData), renderSpecificAnalysisLine(specificAnalysis))
	return strings.Join(parts, "\n")
}

// appendNonEmpty appends every non-empty line to parts.
func appendNonEmpty(parts []string, lines ...string) []string {
	for _, line := range lines {
		if line != "" {
			parts = append(parts, line)
		}
	}
	return parts
}

// renderBranchSourcePurgedLine turns a |srcPurged:branchA,branchB marker
// payload into the operator-facing line for issue #425. Branch names are
// stressed with inline bold; the noun is singular for one branch. Empty
// payload yields "" so callers can skip appending.
func renderBranchSourcePurgedLine(payload string) string {
	if payload == "" {
		return ""
	}
	var branches []string
	for _, b := range strings.Split(payload, ",") {
		if b = strings.TrimSpace(b); b != "" {
			branches = append(branches, inlineBoldStart+b+inlineBoldEnd)
		}
	}
	if len(branches) == 0 {
		return ""
	}
	noun := "branches"
	if len(branches) == 1 {
		noun = "branch"
	}
	return fmt.Sprintf(
		"Source code of %s %s is missing (likely purged in SQS). Migration is executed without the sources.",
		noun, strings.Join(branches, ", "))
}

// renderBranchNoDataLine turns a |noData:branchA,branchB marker payload into
// the operator-facing line for issue #565. Empty payload yields "".
func renderBranchNoDataLine(payload string) string {
	var branches []string
	for _, b := range strings.Split(payload, ",") {
		if b = strings.TrimSpace(b); b != "" {
			branches = append(branches, inlineBoldStart+b+inlineBoldEnd)
		}
	}
	if len(branches) == 0 {
		return ""
	}
	noun, pronoun := "Branch", "it was"
	if len(branches) > 1 {
		noun, pronoun = "Branches", "they were"
	}
	return fmt.Sprintf(
		"%s %s will not be migrated because %s not analyzed for too long and the source code was purged on the source SQS",
		noun, strings.Join(branches, ", "), pronoun)
}

// renderBranchLimitSkipLine turns a |branchLimit:branchA,branchB marker
// payload into the operator-facing line for issue #584. Branch names are
// stressed with inline bold; noun/verb agree for one branch vs. several.
// Empty payload yields "" so callers can skip appending.
func renderBranchLimitSkipLine(payload string) string {
	if payload == "" {
		return ""
	}
	limit := 0
	if rest, ok := strings.CutPrefix(payload, branchLimitPayloadPrefix); ok {
		if num, names, found := strings.Cut(rest, ";"); found {
			if n, err := strconv.Atoi(num); err == nil {
				limit, payload = n, names
			}
		}
	}
	var branches []string
	for _, b := range strings.Split(payload, ",") {
		if b = strings.TrimSpace(b); b != "" {
			branches = append(branches, inlineBoldStart+b+inlineBoldEnd)
		}
	}
	if len(branches) == 0 {
		return ""
	}
	noun, verb := "Branch", "was"
	if len(branches) > 1 {
		noun, verb = "Branches", "were"
	}
	return fmt.Sprintf(
		"%s %s %s not migrated: this project has more long-lived branches than the migration's limit%s (raise it with max_number_of_branches).",
		noun, strings.Join(branches, ", "), verb, describeBranchLimit(limit))
}

// renderDroppedUserPermsLine turns a |userPerms:N marker payload into
// the operator-friendly line. Empty payload, zero, or unparseable
// values yield "" so callers can skip appending. Tense flips for
// predictive vs. actual reports (#353).
func renderDroppedUserPermsLine(payload string, predictive bool) string {
	if payload == "" {
		return ""
	}
	n, err := strconv.Atoi(payload)
	if err != nil || n <= 0 {
		return ""
	}
	verb := "have been dropped"
	if predictive {
		verb = "will be dropped"
	}
	noun := "users"
	if n == 1 {
		noun = "user"
	}
	return fmt.Sprintf("Permissions granted to %d %s %s in the migration", n, noun, verb)
}

// parseScanMarker splits a |scan: marker payload into its state and
// optional reason. The marker schema is "<state>" or "<state>:<reason>"
// where state is "success" / "skipped" / "failed" (or empty when no
// marker was set). Reason is a free-text human-readable explanation
// for the skipped / failed cases; it's empty for success.
func parseScanMarker(scan string) (state, reason string) {
	if scan == "" {
		return "", ""
	}
	if idx := strings.Index(scan, ":"); idx >= 0 {
		return scan[:idx], scan[idx+1:]
	}
	return scan, ""
}

// formatProjectDataSkipped builds the per-project Details line that
// replaces the previous "project data: No / Failed" wording (#359).
// reason is the operator-friendly explanation; when absent we still
// surface the skip itself so a missing reason doesn't silently swallow
// the signal.
func formatProjectDataSkipped(reason string) string {
	if reason == "" {
		return "Project data migration skipped"
	}
	return "Project data migration skipped: " + reason
}

// renderSyncStatsLine turns an attachSyncStats payload
// ("i=42/50,ir=3/2/0/1/4/5,h=10/12,ack=3") into a human-readable line. The marker
// guarantees each segment has a fixed shape ("x=N/M" for fractions,
// "ack=N" for the #323 ACKNOWLEDGED demotion callout); we render the
// fraction and truncated percent, or the count + explanation.
func renderSyncStatsLine(payload string) string {
	var segments []string
	for _, seg := range strings.Split(payload, ",") {
		switch {
		case strings.HasPrefix(seg, "i="):
			if s := formatSyncStatSegment("issues with manual changes", seg[2:]); s != "" {
				segments = append(segments, s)
			}
		case strings.HasPrefix(seg, "ir="):
			if s := formatIssueReasonsSegment(seg[len("ir="):]); s != "" {
				segments = append(segments, s)
			}
		case strings.HasPrefix(seg, "h="):
			if s := formatSyncStatSegment("hotspots with manual changes", seg[2:]); s != "" {
				segments = append(segments, s)
			}
		case strings.HasPrefix(seg, "ack="):
			if s := formatAckDemotedSegment(seg[len("ack="):]); s != "" {
				segments = append(segments, s)
			}
		}
	}
	return strings.Join(segments, "; ")
}

// issueReasonLabels names the ir= segment's slash-separated counts, in
// encodeSyncStats order.
var issueReasonLabels = []string{"false positive", "accepted", "won't fix", "with manual severity", "with custom tags", "with comments"}

// formatIssueReasonsSegment renders the ir= issue reason breakdown, e.g.
// "by reason: 3 false positive, 2 accepted, 4 with comments (an issue counts
// under every reason it matches)". Zero reasons are left out; a malformed
// payload renders nothing.
func formatIssueReasonsSegment(value string) string {
	fields := strings.Split(value, "/")
	if len(fields) != len(issueReasonLabels) {
		return ""
	}
	var parts []string
	for i, f := range fields {
		n, err := strconv.Atoi(f)
		if err != nil {
			return ""
		}
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, issueReasonLabels[i]))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "by reason: " + strings.Join(parts, ", ") + " (an issue counts under every reason it matches)"
}

// formatAckDemotedSegment renders the ACKNOWLEDGED-hotspot segment: "N
// ACKNOWLEDGED hotspot(s) inventoried but not state-synced (comments
// still synced if present)". ACKNOWLEDGED hotspots are counted in the
// %-synced denominator but are never state-transitioned, by policy
// (#527) — not because SonarQube Cloud can't represent the state, as
// the wording previously implied (Cloud's issue model expresses
// ACKNOWLEDGED faithfully as ACCEPTED; see scanreport.HotspotIssueStatus).
// Skipped silently when N is invalid or zero.
func formatAckDemotedSegment(value string) string {
	n, err := strconv.Atoi(value)
	if err != nil || n <= 0 {
		return ""
	}
	noun := "hotspot"
	if n != 1 {
		noun = "hotspots"
	}
	return fmt.Sprintf("%d ACKNOWLEDGED %s inventoried but not state-synced (comments still synced if present)", n, noun)
}

func formatSyncStatSegment(label, fraction string) string {
	slash := strings.Index(fraction, "/")
	if slash <= 0 {
		return ""
	}
	synced, err1 := strconv.Atoi(fraction[:slash])
	actionable, err2 := strconv.Atoi(fraction[slash+1:])
	if err1 != nil || err2 != nil || actionable <= 0 {
		return ""
	}
	pct := synced * 100 / actionable
	return fmt.Sprintf("%d%% of %s synced (%d/%d)", pct, label, synced, actionable)
}

// partialDetails formats the Details column for a Partial / NearPerfect
// item — each issue rendered on its own line, prefixed by the cloud
// key if known. The predictive renderer passes predictive=true so the
// synthetic predict:<task>:<org>:<name> placeholder is suppressed
// (issue #240). Non-synthetic Detail strings are kept so genuinely
// informative content (e.g. transformation notes) still renders.
//
// labelProjectKey mirrors successDetails: when true, a non-empty
// project cloud key is rendered as "New Project Key: <key>" with the
// key bold.
func partialDetails(item EntityItem, predictive, hideCloudKey, labelProjectKey bool) string {
	// Reuse successDetails for the cloud-key / NCD-fallback / project-data
	// header so the |scan: and |ncdFallback: markers are split off and
	// rendered on their own lines (exactly like Succeeded rows), instead
	// of leaving the raw marker embedded inside the bolded project key.
	// Embedding the raw marker previously left the inline-bold span
	// unterminated when a downstream renderer re-split on pdfScanDelimiter (the
	// Markdown report truncated the closing bold marker and the issue
	// lines). Then append the per-item issue lines that make the row
	// Partial / NearPerfect.
	head := successDetails(item, predictive, hideCloudKey, labelProjectKey)
	issues := strings.Join(item.Issues, "\n")
	switch {
	case head != "" && issues != "":
		return head + "\n" + issues
	case issues != "":
		return issues
	default:
		return head
	}
}

// skippedDetails formats the Details column for a Skipped item — prefer the
// explicit detail message; otherwise fall back to the skip reason label.
func skippedDetails(item EntityItem) string {
	if item.Detail != "" {
		return item.Detail
	}
	for _, entry := range skipReasonOrder {
		if entry.Reason == item.SkipReason {
			return entry.Label
		}
	}
	return ""
}

// sectionsWithoutSkipped lists sections for which the per-section counts
// summary suppresses any "skipped" reference. Portfolios are created at the
// enterprise level, so a per-organization skip is not a meaningful concept.
var sectionsWithoutSkipped = map[string]bool{
	"Portfolios": true,
}

// sectionCountSummary returns a one-line counts summary for a section,
// breaking down skipped items by reason.
func sectionCountSummary(section Section) string {
	parts := []string{
		fmt.Sprintf("%d succeeded", len(section.Succeeded)),
	}
	if len(section.NearPerfect) > 0 {
		parts = append(parts, fmt.Sprintf("%d near full migration", len(section.NearPerfect)))
	}
	if len(section.Partial) > 0 {
		parts = append(parts, fmt.Sprintf("%d partial migration", len(section.Partial)))
	}
	actionableFailed, expectedFailed := section.SplitFailed()
	parts = append(parts, fmt.Sprintf("%d failed", len(actionableFailed)))
	if len(expectedFailed) > 0 {
		parts = append(parts, fmt.Sprintf("%d needing no action", len(expectedFailed)))
	}

	if sectionsWithoutSkipped[section.Name] {
		return strings.Join(parts, ", ")
	}

	skipTotal := len(section.Skipped)
	if skipTotal == 0 {
		parts = append(parts, "0 skipped")
		return strings.Join(parts, ", ")
	}
	breakdown := skipBreakdown(section.Skipped)
	if len(breakdown) == 0 {
		parts = append(parts, fmt.Sprintf("%d skipped", skipTotal))
	} else {
		parts = append(parts, fmt.Sprintf("%d skipped (%s)", skipTotal, strings.Join(breakdown, ", ")))
	}
	return strings.Join(parts, ", ")
}

func skipBreakdown(skipped []EntityItem) []string {
	counts := make(map[string]int)
	for _, item := range skipped {
		counts[item.SkipReason]++
	}
	var parts []string
	for _, entry := range skipReasonOrder {
		if c := counts[entry.Reason]; c > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", c, lowerLabelPreservingProductName(entry.Label)))
		}
		delete(counts, entry.Reason)
	}
	// Whatever is left carries a reason skipReasonOrder has no entry
	// for. It is still part of the total in front of the breakdown, so
	// leaving it out made the two disagree: "284 skipped (6 not
	// applicable on SonarQube cloud, 268 left at default value on
	// SonarQube server)" accounts for 274. Listing the raw reason is
	// less pretty than a curated label and much better than a total
	// nobody can reconcile.
	for _, reason := range sortedCountedReasons(counts) {
		parts = append(parts, fmt.Sprintf("%d %s", counts[reason], reason))
	}
	return parts
}

// sortedCountedReasons returns the reasons with a non-zero count, in a
// deterministic order so the rendered report is byte-stable.
func sortedCountedReasons(counts map[string]int) []string {
	out := make([]string, 0, len(counts))
	for reason, c := range counts {
		if c > 0 {
			out = append(out, reason)
		}
	}
	sort.Strings(out)
	return out
}

func renderTableHeader(pdf *fpdf.Fpdf, headers []string, widths []float64) {
	// Sonar primary (#126ed3) bg + white Lora Bold text (#167).
	// Cell borders use the Sonar grey (#9e9e9e) set via SetDrawColor.
	pdf.SetDrawColor(colorSonarGrey[0], colorSonarGrey[1], colorSonarGrey[2])
	setFillColor(pdf, colorSonarBlue)
	pdf.SetTextColor(255, 255, 255)
	pdf.SetFont(pdfFontFamilyHeading, "B", 8)
	for i, h := range headers {
		pdf.CellFormat(widths[i], 6, h, "1", 0, "L", true, 0, "")
	}
	pdf.Ln(-1)
}

func parseProjectData(detail string) (string, string) {
	idx := strings.Index(detail, pdfScanDelimiter)
	if idx < 0 {
		return detail, ""
	}
	return detail[:idx], detail[idx+6:]
}

// parseProjectDetailMarkers splits an EntityItem's Detail string
// into its constituent parts: the cloud key, the project-data status
// (or empty), the NCD fallback source type (or empty), the #356
// per-project issue/hotspot sync stats payload (or empty), and the
// #353 dropped-user-permissions count payload (or empty). Markers
// are stripped in reverse-attachment order so trailing payloads
// don't get absorbed into earlier ones' suffix matching.
func parseProjectDetailMarkers(detail string) (cloudKey, scan, ncdFallback, syncStats, userPerms, srcPurged, branchLimit, noData, specificAnalysis string) {
	cloudKey = detail
	// userPerms marker (always last when present — attachDroppedUserPerms
	// runs after attachSyncStats / attachBranchSourcePurged / attachBranchLimitSkips).
	if idx := strings.Index(cloudKey, "|userPerms:"); idx >= 0 {
		userPerms = cloudKey[idx+len("|userPerms:"):]
		cloudKey = cloudKey[:idx]
	}
	// specificAnalysis marker (#696 — attached after noData, before userPerms).
	if idx := strings.Index(cloudKey, "|specificAnalysis:"); idx >= 0 {
		specificAnalysis = cloudKey[idx+len("|specificAnalysis:"):]
		cloudKey = cloudKey[:idx]
	}
	// noData marker (#565 — branches not migrated because their data was
	// purged; attached after branchLimit, before userPerms).
	if idx := strings.Index(cloudKey, "|noData:"); idx >= 0 {
		noData = cloudKey[idx+len("|noData:"):]
		cloudKey = cloudKey[:idx]
	}
	// branchLimit marker (#584 — branches dropped by the per-project hard
	// branch cap; attached after srcPurged, before userPerms).
	if idx := strings.Index(cloudKey, "|branchLimit:"); idx >= 0 {
		branchLimit = cloudKey[idx+len("|branchLimit:"):]
		cloudKey = cloudKey[:idx]
	}
	// srcPurged marker (#425 — branches migrated without their purged
	// source; attached after syncStats, before branchLimit/userPerms).
	if idx := strings.Index(cloudKey, "|srcPurged:"); idx >= 0 {
		srcPurged = cloudKey[idx+len("|srcPurged:"):]
		cloudKey = cloudKey[:idx]
	}
	// syncStats marker.
	if idx := strings.Index(cloudKey, "|syncStats:"); idx >= 0 {
		syncStats = cloudKey[idx+len("|syncStats:"):]
		cloudKey = cloudKey[:idx]
	}
	// scan marker.
	if idx := strings.Index(cloudKey, pdfScanDelimiter); idx >= 0 {
		scan = cloudKey[idx+len(pdfScanDelimiter):]
		cloudKey = cloudKey[:idx]
	}
	// NCD fallback marker.
	if idx := strings.Index(cloudKey, "|ncdFallback:"); idx >= 0 {
		ncdFallback = cloudKey[idx+len("|ncdFallback:"):]
		cloudKey = cloudKey[:idx]
	}
	return cloudKey, scan, ncdFallback, syncStats, userPerms, srcPurged, branchLimit, noData, specificAnalysis
}

func checkPageBreak(pdf *fpdf.Fpdf, h float64) {
	_, pageH := pdf.GetPageSize()
	_, _, _, bottom := pdf.GetMargins()
	if pdf.GetY()+h > pageH-bottom-10 {
		pdf.AddPage()
	}
}

func setColor(pdf *fpdf.Fpdf, c [3]int) {
	pdf.SetTextColor(c[0], c[1], c[2])
}

func setFillColor(pdf *fpdf.Fpdf, c [3]int) {
	pdf.SetFillColor(c[0], c[1], c[2])
}

func truncate(s string, maxLen int) string {
	s = sanitizeForPDF(s)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}

// sanitizeForPDF replaces runes outside the Unicode Basic Multilingual Plane
// (codepoints ≥ U+10000, i.e. astral-plane characters such as most emoji)
// with "?". fpdf v0.9.0's CID font map is sized for the BMP only and panics
// with an index-out-of-range error on any astral-plane rune. The embedded
// Noto Sans LGC font would not have glyphs for those characters anyway —
// replacing them keeps the rest of the string (accented Latin, Greek,
// Cyrillic, BMP symbols) rendering correctly.
func sanitizeForPDF(s string) string {
	hasAstral := false
	for _, r := range s {
		if r >= 0x10000 {
			hasAstral = true
			break
		}
	}
	if !hasAstral {
		return s
	}
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r >= 0x10000 {
			out = append(out, '?')
		} else {
			out = append(out, r)
		}
	}
	return string(out)
}

func itoa(n int) string {
	return fmt.Sprintf("%d", n)
}

// lowerLabelPreservingProductName lowercases a skip-reason label for
// the per-section counts summary line ("3 not applicable on SonarQube
// cloud") while keeping the "SonarQube" product name properly cased.
// A naïve strings.ToLower would render "sonarqube" — readable, but
// inconsistent with the way the product is named everywhere else in
// the report.
func lowerLabelPreservingProductName(s string) string {
	out := strings.ToLower(s)
	return strings.ReplaceAll(out, "sonarqube", "SonarQube")
}

// ---------------------------------------------------------------------------
// Runtime telemetry renderers (#240+).
//
// Everything below renders the migrate engine's per-run telemetry that is
// collected from the run directory (run_meta.json / run_events.jsonl) into
// the in-memory MigrationSummary. All of these renderers are NO-OPs when
// their backing slice is empty / the start time is zero, so predictive
// reports — which never populate the runtime fields — produce no extra
// pages. They reuse the existing colour / font constants and table header
// helper; no new fonts, images, or colours are introduced.
// ---------------------------------------------------------------------------

// renderSectionHeading draws a section heading using the same heading
// idiom as renderLimitations / renderSection (Lora Bold, Sonar primary)
// with the surrounding spacing + page-break guard, so every runtime
// section is visually consistent with the rest of the report.
func renderSectionHeading(pdf *fpdf.Fpdf, title string) {
	pdf.Ln(8)
	checkPageBreak(pdf, 30)
	setColor(pdf, colorSonarBlue)
	pdf.SetFont(pdfFontFamilyHeading, "B", 14)
	pdf.CellFormat(0, 10, sanitizeForPDF(title), "", 1, "L", false, 0, "")
	setColor(pdf, colorBlack)
}

// renderSubHeading draws a smaller heading used to title an individual
// table inside a multi-table runtime section (e.g. the per-table titles
// in renderBottlenecks / renderWarningsLedger).
func renderSubHeading(pdf *fpdf.Fpdf, title string) {
	pdf.Ln(3)
	checkPageBreak(pdf, 20)
	setColor(pdf, colorSonarBlue)
	pdf.SetFont(pdfFontFamilyHeading, "B", 11)
	pdf.CellFormat(0, 8, sanitizeForPDF(title), "", 1, "L", false, 0, "")
	setColor(pdf, colorBlack)
}

// formatDuration renders a time.Duration human-readably (e.g. "1m2s",
// "350ms"). Sub-second durations keep their native String() form;
// second-or-longer durations are truncated to whole seconds so the
// table column stays compact ("1m2.34s" → "1m2s").
func formatDuration(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	if d < time.Second {
		return d.String()
	}
	return d.Truncate(time.Second).String()
}

// kvCellPad is the internal left padding subtracted from a wrapping
// column's width before SplitLines / drawWrappedCell measure + draw it,
// mirroring the detailsCellPad used by renderUnifiedTable.
const kvCellPad = 1.0

const (
	// kvLineH / kvFontSize are the per-line height and font size used by
	// every runtime KV table row.
	kvLineH    = 5.0
	kvFontSize = 8.0
	// kvWrapWidthThreshold: columns wider than this word-wrap via
	// drawWrappedCell; narrower columns render with a single CellFormat
	// at the full row height. This keeps long values (endpoints, error
	// notes, task ids, skip reasons) inside their cell.
	kvWrapWidthThreshold = 34.0
)

// kvCell returns the sanitized text for column c of a row, or "" when the
// row is shorter than the header set.
func kvCell(row []string, c int) string {
	if c < len(row) {
		return sanitizeForPDF(row[c])
	}
	return ""
}

// kvMeasureRow word-wraps every wide column of a row and returns the
// per-column wrapped lines plus the tallest line count (≥1). The caller
// must have already selected the kv body font.
func kvMeasureRow(pdf *fpdf.Fpdf, row []string, widths []float64, headers []string) (wrapped [][][]byte, lineCount int) {
	lineCount = 1
	wrapped = make([][][]byte, len(headers))
	for c := range headers {
		if c >= len(widths) || widths[c] <= kvWrapWidthThreshold {
			continue
		}
		lines := pdf.SplitLines([]byte(kvCell(row, c)), widths[c]-kvCellPad)
		if len(lines) < 1 {
			lines = [][]byte{[]byte(kvCell(row, c))}
		}
		wrapped[c] = lines
		if len(lines) > lineCount {
			lineCount = len(lines)
		}
	}
	return wrapped, lineCount
}

// kvDrawRow draws a single measured row at the cursor's current position
// and leaves the cursor at the start of the next row.
func kvDrawRow(pdf *fpdf.Fpdf, row []string, widths []float64, headers []string, wrapped [][][]byte, lineCount int) {
	rowHeight := float64(lineCount) * kvLineH
	rowStartX := pdf.GetX()
	rowStartY := pdf.GetY()
	x := rowStartX
	for c := range headers {
		w := 0.0
		if c < len(widths) {
			w = widths[c]
		}
		pdf.SetXY(x, rowStartY)
		if c < len(widths) && widths[c] > kvWrapWidthThreshold {
			// Wide column — wrap the text across the row's height.
			drawWrappedCell(pdf, w, kvLineH, lineCount, wrapped[c])
		} else {
			pdf.CellFormat(w, rowHeight, kvCell(row, c), "1", 0, "L", true, 0, "")
		}
		x += w
	}
	// Advance to the next row regardless of which column drew last
	// (drawWrappedCell leaves the cursor flush-right at the row top).
	pdf.SetXY(rowStartX, rowStartY+rowHeight)
}

// renderKVTable draws a heading, the shared column header (via the
// existing renderTableHeader), and one row per entry in `rows`. Columns
// whose width is "wide" wrap their text with drawWrappedCell; short
// columns render with a single CellFormat. The row height is the tallest
// wrapped column.
//
// Unlike renderUnifiedTable, this helper repeats the column header on
// every continuation page: before drawing each row, if the row would
// cross the page's bottom margin, it calls pdf.AddPage() and re-draws the
// header via renderTableHeader. This keeps the long runtime tables
// readable across page breaks.
//
// No-op when there are no rows so an empty sub-table renders nothing.
func renderKVTable(pdf *fpdf.Fpdf, title string, headers []string, widths []float64, rows [][]string) {
	if len(rows) == 0 {
		return
	}
	if title != "" {
		renderSubHeading(pdf, title)
	}
	renderTableHeader(pdf, headers, widths)

	_, pageH := pdf.GetPageSize()
	_, _, _, bottom := pdf.GetMargins()
	pageBottom := pageH - bottom

	for i, row := range rows {
		pdf.SetFont(pdfFontFamilyBody, "", kvFontSize)
		wrapped, lineCount := kvMeasureRow(pdf, row, widths, headers)
		rowHeight := float64(lineCount) * kvLineH

		// Repeat the header on continuation pages. The existing
		// renderUnifiedTable relies on checkPageBreak only; these long
		// tables additionally re-draw their header so every page is
		// self-describing.
		if pdf.GetY()+rowHeight > pageBottom {
			pdf.AddPage()
			renderTableHeader(pdf, headers, widths)
		}

		if i%2 == 0 {
			setFillColor(pdf, colorLightGray)
		} else {
			setFillColor(pdf, colorWhite)
		}
		setColor(pdf, colorBlack)
		pdf.SetFont(pdfFontFamilyBody, "", kvFontSize)
		kvDrawRow(pdf, row, widths, headers, wrapped, lineCount)
	}
}

// renderRunMetadata renders the "Run metadata" section: a small key/value
// block with the run's Started / Completed timestamps, total elapsed wall
// time, a duration breakdown across the 4 coarse migration phases (#530),
// and overall status. The Run ID already appears on the title page, so
// it is intentionally omitted here. No-op for predictive reports, where
// StartedAt is the zero time.
func renderRunMetadata(pdf *fpdf.Fpdf, summary *MigrationSummary) {
	if summary.StartedAt.IsZero() {
		return
	}
	renderSectionHeading(pdf, "Run metadata")

	rows := [][]string{
		{"Started", summary.StartedAt.Format(dateTimeLayout)},
		{"Completed", summary.CompletedAt.Format(dateTimeLayout)},
		{"Total elapsed", formatDuration(summary.TotalElapsed)},
	}
	for _, ph := range summary.PhaseBreakdown {
		rows = append(rows, []string{ph.Name, formatDuration(ph.Duration)})
	}
	rows = append(rows, []string{"Overall status", summary.OverallStatus})
	// No per-table sub-heading (the section heading already names it);
	// pass an empty title so renderKVTable only draws the column header.
	renderKVTable(pdf, "", []string{"Field", "Value"}, []float64{50, 130}, rows)
	renderCoveredRuns(pdf, summary)
}

// renderCoveredRuns lists the migrate runs a cumulative report covers
// (#667), under the latest run's own metadata. No-op for a single run.
func renderCoveredRuns(pdf *fpdf.Fpdf, summary *MigrationSummary) {
	if len(summary.Runs) == 0 {
		return
	}
	rows := make([][]string, 0, len(summary.Runs))
	for _, r := range summary.Runs {
		rows = append(rows, []string{r.RunID, r.StartedAt, r.CompletedAt, r.OverallStatus})
	}
	renderKVTable(pdf, fmt.Sprintf("Cumulative over %d migration runs (timings above are of run %s)", len(summary.Runs), summary.RunID),
		[]string{"Run ID", "Started", "Completed", "Overall Status"}, []float64{40, 50, 50, 40}, rows)
}

// renderBottlenecks renders the "Performance bottlenecks" section as three
// key/value tables: phase timings, the slowest tasks, and per-branch CE
// activity. No-op when Phases, Tasks and Branches are all empty.
func renderBottlenecks(pdf *fpdf.Fpdf, summary *MigrationSummary) {
	if len(summary.Phases) == 0 && len(summary.Tasks) == 0 && len(summary.Branches) == 0 {
		return
	}
	renderSectionHeading(pdf, "Performance bottlenecks")

	// Phase timings.
	phaseRows := make([][]string, 0, len(summary.Phases))
	for _, p := range summary.Phases {
		phaseRows = append(phaseRows, []string{
			p.Phase,
			itoa(p.Tasks),
			formatDuration(p.Duration),
		})
	}
	renderKVTable(pdf, "Phase timings",
		[]string{"Phase", "Tasks", "Duration"},
		[]float64{110, 30, 40},
		phaseRows)

	// Slowest tasks — sort a copy descending by duration so the heaviest
	// tasks lead the table.
	slowest := make([]TaskTiming, len(summary.Tasks))
	copy(slowest, summary.Tasks)
	sort.SliceStable(slowest, func(i, j int) bool {
		return slowest[i].Duration > slowest[j].Duration
	})
	taskRows := make([][]string, 0, len(slowest))
	for _, t := range slowest {
		ok := "Yes"
		if !t.OK {
			ok = "No"
		}
		taskRows = append(taskRows, []string{
			t.Task,
			itoa(t.Phase),
			formatDuration(t.Duration),
			ok,
			fmtFailedItems(t),
		})
	}
	renderKVTable(pdf, "Slowest tasks",
		[]string{"Task", "Phase", "Duration", "OK", "Failed Items"},
		[]float64{85, 20, 25, 15, 35},
		taskRows)

	// Per-branch CE activity. Project leads the row because branch names
	// repeat across projects — nearly every project has a "main".
	branchRows := make([][]string, 0, len(summary.Branches))
	for _, b := range summary.Branches {
		branchRows = append(branchRows, []string{
			b.Project,
			b.Branch,
			b.Type,
			b.Status,
			b.TaskID,
		})
	}
	renderKVTable(pdf, "Per-branch CE activity",
		[]string{"Project", "Branch", "Type", "Status", "Task Id"},
		[]float64{50, 35, 20, 25, 50},
		branchRows)
}

// renderFailureLedger renders the "Failure ledger" section: one table of
// entity-level failures. The Error column is the only wide column and
// wraps. No-op when there are no failures.
func renderFailureLedger(pdf *fpdf.Fpdf, summary *MigrationSummary) {
	if len(summary.Failures) == 0 {
		return
	}
	renderSectionHeading(pdf, "Failure ledger")

	rows := make([][]string, 0, len(summary.Failures))
	for _, f := range summary.Failures {
		rows = append(rows, []string{
			f.EntityType,
			f.EntityName,
			f.Project,
			f.Organization,
			f.HTTPStatus,
			failureCauseLabel(f.Cause),
			f.ErrorMessage,
		})
	}
	renderKVTable(pdf, "",
		[]string{"Entity Type", "Name", "Project", "Organization", "HTTP", "Cause", "Error"},
		[]float64{24, 30, 30, 22, 12, 26, 36},
		rows)

	renderFailureCauses(pdf, summary)
}

// renderFailureCauses renders "Why these failed" — one block per distinct
// cause with its explanation and remediation.
//
// One block per cause rather than per row: a run can produce tens of
// thousands of failures from a single cause (one customer run produced
// 42,048 from one), and repeating the same paragraph on every row would bury
// the handful of causes that actually differ.
func renderFailureCauses(pdf *fpdf.Fpdf, summary *MigrationSummary) {
	if len(summary.FailureCauses) == 0 {
		return
	}
	renderSubHeading(pdf, "Why these failed")

	rows := make([][]string, 0, len(summary.FailureCauses)*2)
	for _, c := range summary.FailureCauses {
		label := fmt.Sprintf("%s (%d)", failureCauseLabel(c.Cause), c.Count)
		explanation := c.Why
		if c.Remediation != "" {
			explanation += "\n\nWhat to do: " + c.Remediation
		}
		if c.Reportable {
			explanation += "\n\nPlease report this — it indicates a defect in the migration tool, not a limitation of SonarQube Cloud."
		}
		if len(c.Entities) > 0 {
			explanation += "\n\nExamples: " + strings.Join(c.Entities, ", ")
		}
		rows = append(rows, []string{label, explanation})
	}
	renderKVTable(pdf, "", []string{"Cause", "Explanation"}, []float64{50, 130}, rows)
}

// renderWarningsLedger renders the "Warnings ledger" section as up to
// four key/value sub-tables: HTTP retries, branch skips, gate condition
// skips/remaps, and metric remaps. Each sub-table no-ops when its slice
// is empty (renderKVTable returns early on zero rows), and the whole
// section no-ops when every slice is empty.
func renderWarningsLedger(pdf *fpdf.Fpdf, summary *MigrationSummary) {
	w := summary.Warnings
	if len(w.Retries) == 0 && len(w.BranchSkips) == 0 &&
		len(w.GateConditions) == 0 && len(w.MetricRemaps) == 0 &&
		len(w.ForcedMainBranches) == 0 {
		return
	}
	renderSectionHeading(pdf, "Warnings ledger")

	// Retries.
	retryRows := make([][]string, 0, len(w.Retries))
	for _, r := range w.Retries {
		retryRows = append(retryRows, []string{
			r.Method,
			r.Endpoint,
			itoa(r.Count),
			itoa(r.MaxAttempt),
			r.LastStatus,
		})
	}
	renderKVTable(pdf, "Retries",
		[]string{"Method", "Endpoint", "Retries", "Max Attempt", "Last Status"},
		[]float64{20, 70, 20, 28, 24},
		retryRows)

	// Branch skips.
	skipRows := make([][]string, 0, len(w.BranchSkips))
	for _, b := range w.BranchSkips {
		skipRows = append(skipRows, []string{
			b.Branch,
			itoa(b.Findings),
			b.Reason,
		})
	}
	renderKVTable(pdf, "Branch Skips",
		[]string{"Branch", "Findings", "Reason"},
		[]float64{50, 25, 95},
		skipRows)

	// Gate condition skips / remaps.
	gateRows := make([][]string, 0, len(w.GateConditions))
	for _, g := range w.GateConditions {
		gateRows = append(gateRows, []string{
			g.Gate,
			g.Metric,
			g.Action,
			g.Note,
		})
	}
	renderKVTable(pdf, "Gate Condition Skips",
		[]string{"Gate", "Metric", "Action", "Note"},
		[]float64{40, 40, 25, 65},
		gateRows)

	// Metric remaps.
	remapRows := make([][]string, 0, len(w.MetricRemaps))
	for _, m := range w.MetricRemaps {
		remapRows = append(remapRows, []string{
			m.Gate,
			m.SourceMetric,
			m.TargetMetric,
		})
	}
	renderKVTable(pdf, "Metric Remaps",
		[]string{"Gate", "Source Metric", "Target Metric"},
		[]float64{50, 60, 60},
		remapRows)

	// Force-included main branches.
	forcedMainRows := make([][]string, 0, len(w.ForcedMainBranches))
	for _, f := range w.ForcedMainBranches {
		forcedMainRows = append(forcedMainRows, []string{
			f.Project,
			f.Branch,
			f.AnalysisDate,
			f.Cutoff,
		})
	}
	renderKVTable(pdf, "Force-Included Main Branches",
		[]string{"Project", "Branch", "Analysis Date", "Cutoff"},
		[]float64{45, 45, 35, 35},
		forcedMainRows)
}

// renderBranchProjectData renders the "Branch project data" section: one
// table summarising every branch's packaging / submission stats. The Skip
// Reason column is the only wide column and wraps. No-op when there are no
// branches.
func renderBranchProjectData(pdf *fpdf.Fpdf, summary *MigrationSummary) {
	if len(summary.Branches) == 0 {
		return
	}
	renderSectionHeading(pdf, "Branch project data")

	rows := make([][]string, 0, len(summary.Branches))
	for _, b := range summary.Branches {
		zipBytes := ""
		if b.ZipBytes > 0 {
			zipBytes = fmt.Sprintf("%d", b.ZipBytes)
		}
		rows = append(rows, []string{
			b.Project,
			b.Branch,
			b.Type,
			b.Status,
			itoa(b.Issues),
			itoa(b.ExternalIssues),
			itoa(b.Components),
			itoa(b.ActiveRules),
			zipBytes,
			b.SkipReason,
		})
	}
	renderKVTable(pdf, "",
		[]string{"Project", "Branch", "Type", "Status", "Issues", "External", "Components", "Active Rules", "Zip Bytes", "Skip Reason"},
		[]float64{30, 22, 14, 16, 12, 14, 20, 18, 16, 18},
		rows)
}
