package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ItsJennyFiggy/plane-mcp/internal/config"
	"github.com/ItsJennyFiggy/plane-mcp/internal/plane"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"
)

// ---------------------------------------------------------------------------
// Interfaces — thin seams that allow tests to inject mock implementations.
// The production code uses *plane.Client and *plane.Resolver which must satisfy
// these interfaces (the methods are added by a parallel agent).
// ---------------------------------------------------------------------------

// planeClient abstracts all Plane API calls made by the tool handlers.
type planeClient interface {
	ListProjects(ctx context.Context) ([]plane.Project, error)
	CreateProject(ctx context.Context, params plane.CreateProjectParams) (*plane.Project, error)
	ListProjectMembers(ctx context.Context, projectID string) ([]plane.ProjectMember, error)
	AddProjectMembers(ctx context.Context, projectID string, members []plane.ProjectMemberInput) error
	GetWorkItemByIdentifier(ctx context.Context, projectIdentifier string, sequenceID int) (*plane.WorkItem, error)
	ListIntakeWorkItems(ctx context.Context, projectID string) ([]plane.IntakeWorkItem, error)
	GetIntakeWorkItem(ctx context.Context, projectID, issueID string) (*plane.IntakeWorkItem, error)
	TransitionIntakeWorkItem(ctx context.Context, projectID, issueID string, body map[string]any) (*plane.IntakeWorkItem, error)
	CreateIntakeWorkItem(ctx context.Context, projectID string, body map[string]any) (*plane.IntakeWorkItem, error)
	ListWorkItems(ctx context.Context, projectID string, params map[string]string) ([]plane.WorkItem, error)
	SearchWorkItems(ctx context.Context, params map[string]string) ([]plane.SearchWorkItemResult, error)
	CreateWorkItem(ctx context.Context, projectID string, body map[string]any) (*plane.WorkItem, error)
	CreateWorkItemComment(ctx context.Context, projectID, itemID, comment string) error
	UpdateWorkItem(ctx context.Context, projectID, itemID string, body map[string]any) (*plane.WorkItem, error)
	CreateWorkItemLink(ctx context.Context, projectID, itemID, linkURL, title string) error
	AddWorkItemsToModule(ctx context.Context, projectID, moduleID string, workItemIDs []string) error
	ListLabels(ctx context.Context, projectID string) ([]plane.Label, error)
	CreateLabel(ctx context.Context, projectID, name, color string) (*plane.Label, error)
	UpdateLabel(ctx context.Context, projectID, labelID, name, color string) (*plane.Label, error)
	DeleteLabel(ctx context.Context, projectID, labelID string) error
	ListStates(ctx context.Context, projectID string) ([]plane.State, error)
	ListModules(ctx context.Context, projectID string) ([]plane.Module, error)
	ListComments(ctx context.Context, projectID, workItemID string) ([]plane.Comment, error)
	GetLastComment(ctx context.Context, projectID, workItemID string) (*plane.Comment, error)
	GetWorkItem(ctx context.Context, projectID, workItemID string) (*plane.WorkItem, error)
	ListWorkItemRelations(ctx context.Context, projectID, workItemID string) (*plane.WorkItemRelations, error)
	CreateWorkItemRelation(ctx context.Context, projectID, workItemID, relationType string, issues []string) error
	DeleteWorkItem(ctx context.Context, projectID, workItemID string) error
}

// planeResolver abstracts all name-resolution calls made by the tool handlers.
type planeResolver interface {
	GetCallerID(ctx context.Context) (string, error)
	ResolveProject(ctx context.Context, input string) (*plane.Project, error)
	ResolveState(ctx context.Context, projectID string, input string) (*plane.State, error)
	ResolveLabel(ctx context.Context, projectID string, input string) (*plane.Label, error)
	ResolveModule(ctx context.Context, projectID string, input string) (*plane.Module, error)
	ResolveMember(ctx context.Context, input string) (*plane.Member, error)
}

// planeFormatter abstracts work item formatting.
// This seam exists so tests can verify output without running a full resolver chain.
type planeFormatter interface {
	FormatWorkItemYAML(ctx context.Context, item *plane.WorkItem, detail string) (string, error)
	FormatWorkItemsYAML(ctx context.Context, items []plane.WorkItem, detail string) (string, error)
	FormatIntakeWorkItemsYAML(ctx context.Context, items []plane.IntakeWorkItem) (string, error)
}

// resolverFormatter wraps a *plane.Resolver and delegates to the plane package formatters.
type resolverFormatter struct {
	resolver *plane.Resolver
}

func (f *resolverFormatter) FormatWorkItemYAML(ctx context.Context, item *plane.WorkItem, detail string) (string, error) {
	return plane.FormatWorkItemYAML(ctx, item, f.resolver, detail)
}

func (f *resolverFormatter) FormatWorkItemsYAML(ctx context.Context, items []plane.WorkItem, detail string) (string, error) {
	return plane.FormatWorkItemsYAML(ctx, items, f.resolver, detail)
}

func (f *resolverFormatter) FormatIntakeWorkItemsYAML(ctx context.Context, items []plane.IntakeWorkItem) (string, error) {
	return plane.FormatIntakeWorkItemsYAML(ctx, items)
}

// ---------------------------------------------------------------------------
// Helper utilities
// ---------------------------------------------------------------------------

// parseIdentifier splits "PROJ-123" into ("PROJ", 123).
// It splits on the LAST hyphen to support project identifiers like "MY-PROJ-123".
// Returns an error if the format is wrong or the sequence number is not a positive integer.
func parseIdentifier(id string) (string, int, error) {
	idx := strings.LastIndex(id, "-")
	if idx < 0 || idx == 0 || idx == len(id)-1 {
		return "", 0, fmt.Errorf("invalid identifier %q: expected format PROJECT-N", id)
	}

	projPart := id[:idx]
	seqPart := id[idx+1:]

	seqID, err := strconv.Atoi(seqPart)
	if err != nil {
		return "", 0, fmt.Errorf("invalid identifier %q: sequence number %q is not an integer", id, seqPart)
	}
	if seqID <= 0 {
		return "", 0, fmt.Errorf("invalid identifier %q: sequence number must be a positive integer, got %d", id, seqID)
	}

	return projPart, seqID, nil
}

var knownToolNames = []string{
	"accept_intake_work_item",
	"add_comment",
	"add_label_to_work_item",
	"add_project_members",
	"assign_work_item",
	"clear_parent",
	"create_intake_work_item",
	"create_project",
	"create_project_label",
	"create_task",
	"decline_intake_work_item",
	"delete_project_label",
	"find_my_work",
	"get_intake_work_item",
	"get_last_comment",
	"get_work_item",
	"list_children",
	"list_comments",
	"list_intake_work_items",
	"list_modules",
	"list_project_labels",
	"list_project_members",
	"list_projects",
	"list_relations",
	"list_states",
	"list_work_items",
	"mark_intake_duplicate",
	"move_work_item",
	"provision_standard_labels",
	"remove_label_from_work_item",
	"remove_relation",
	"report_progress",
	"search_work_items",
	"set_module",
	"set_parent",
	"set_relation",
	"snooze_intake_work_item",
	"submit_for_review",
	"update_intake_work_item",
	"update_project_label",
	"update_work_item",
}

// KnownToolNames returns a sorted copy of all Plane tool names registered by Register.
func KnownToolNames() []string {
	out := make([]string, len(knownToolNames))
	copy(out, knownToolNames)
	return out
}

// ValidateToolAllowlist logs a warning if PLANE_MCP_TOOLS contains unknown tool names.
// Validation is intentionally fail-open so typos surface in logs without blocking startup.
func ValidateToolAllowlist(cfg *config.Config, logf func(string, ...any)) {
	if cfg == nil || len(cfg.PlaneMCPTools) == 0 || logf == nil {
		return
	}
	known := make(map[string]struct{}, len(knownToolNames)+1)
	for _, name := range knownToolNames {
		known[name] = struct{}{}
	}
	known["ping"] = struct{}{}

	var unknown []string
	for _, tool := range cfg.PlaneMCPTools {
		if _, ok := known[tool]; !ok {
			unknown = append(unknown, tool)
		}
	}
	if len(unknown) > 0 {
		logf("WARNING: PLANE_MCP_TOOLS contains unknown tool name(s): %s", strings.Join(unknown, ", "))
	}
}

// shouldRegister returns whether a tool with the given name should be registered,
// given the configured profile and explicit tool allowlist.
//
// If cfg.PlaneMCPTools is non-empty, return true only if name is in that list.
// Otherwise return true if cfg.PlaneMCPProfile matches any of allowedProfiles.
func shouldRegister(name string, allowedProfiles []string, cfg *config.Config) bool {
	if len(cfg.PlaneMCPTools) > 0 {
		for _, t := range cfg.PlaneMCPTools {
			if t == name {
				return true
			}
		}
		return false
	}

	for _, p := range allowedProfiles {
		if cfg.PlaneMCPProfile == p {
			return true
		}
	}
	return false
}

// toolError returns a CallToolResult representing a tool-level error.
// The error is returned as MCP tool content with IsError=true so the LLM can self-correct.
func toolError(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{
			&mcp.TextContent{Text: msg},
		},
	}
}

// toolText returns a successful CallToolResult with the given text.
func toolText(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: text},
		},
	}
}

// getProjectID safely extracts the project ID from an Expandable[Project],
// preferring Val.ID if Val is present, falling back to the ID field.
func getProjectID(p plane.Expandable[plane.Project]) string {
	if p.Val != nil {
		return p.Val.ID
	}
	return p.ID
}

// Inline-span and list-item patterns used by the Markdown converter.
var (
	inlineCodeRe  = regexp.MustCompile("`([^`]+)`")
	boldRe        = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	italicRe      = regexp.MustCompile(`\*([^*]+)\*`)
	taskItemRe    = regexp.MustCompile(`^[-*]\s+\[([ xX])\]\s*(.*)$`)
	orderedItemRe = regexp.MustCompile(`^\d+\.\s+(.*)$`)
)

// escapeHTML escapes the minimal set of HTML-significant characters so user text
// cannot inject markup. Quotes/apostrophes are intentionally left intact to keep
// the converted output readable.
func escapeHTML(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}

// convertInline escapes a span of text and applies inline Markdown emphasis:
// inline code, then bold, then italic (bold before italic so `**x**` is not
// mis-parsed as nested italics).
func convertInline(s string) string {
	s = escapeHTML(s)
	s = inlineCodeRe.ReplaceAllString(s, "<code>$1</code>")
	s = boldRe.ReplaceAllString(s, "<strong>$1</strong>")
	s = italicRe.ReplaceAllString(s, "<em>$1</em>")
	return s
}

// headingLevel returns the heading level (1–6) if the line is an ATX heading
// (`# ` … `###### `), or 0 otherwise. A space must follow the hashes.
func headingLevel(t string) int {
	n := 0
	for n < len(t) && t[n] == '#' {
		n++
	}
	if n >= 1 && n <= 6 && n < len(t) && t[n] == ' ' {
		return n
	}
	return 0
}

func isUnorderedItem(t string) bool {
	return strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ")
}

func isOrderedItem(t string) bool { return orderedItemRe.MatchString(t) }

func isTaskItem(t string) bool { return taskItemRe.MatchString(t) }

func isHorizontalRule(t string) bool {
	return t == "---" || t == "***" || t == "___"
}

// isBlockStart reports whether a trimmed line begins a non-paragraph block, used
// to terminate paragraph accumulation.
func isBlockStart(t string) bool {
	return headingLevel(t) > 0 ||
		strings.HasPrefix(t, "```") ||
		isHorizontalRule(t) ||
		strings.HasPrefix(t, ">") ||
		isOrderedItem(t) ||
		isTaskItem(t) ||
		isUnorderedItem(t)
}

// convertDescriptionToHTML converts a Markdown description into Plane-native
// editor HTML. It is a line-based block parser supporting headings, ordered /
// unordered / task lists, fenced code blocks, blockquotes, horizontal rules, and
// paragraphs, with inline bold/italic/code spans. Block types outside this set
// (tables, callouts, links, etc.) degrade to plain paragraphs.
func convertDescriptionToHTML(desc string) string {
	if desc == "" {
		return ""
	}

	lines := strings.Split(desc, "\n")
	var b strings.Builder
	i := 0

	for i < len(lines) {
		trimmed := strings.TrimSpace(lines[i])

		switch {
		case trimmed == "":
			i++

		case strings.HasPrefix(trimmed, "```"):
			// Fenced code block — collect verbatim until the closing fence.
			// Trailing \r is stripped from each line so CRLF input does not
			// leak a carriage-return into the rendered <pre><code> block.
			i++
			var code []string
			for i < len(lines) && strings.TrimSpace(lines[i]) != "```" {
				code = append(code, strings.TrimRight(lines[i], "\r"))
				i++
			}
			if i < len(lines) {
				i++ // consume closing fence
			}
			b.WriteString("<pre><code>")
			b.WriteString(escapeHTML(strings.Join(code, "\n")))
			b.WriteString("</code></pre>")

		case isHorizontalRule(trimmed):
			b.WriteString("<hr>")
			i++

		case headingLevel(trimmed) > 0:
			level := headingLevel(trimmed)
			content := strings.TrimSpace(trimmed[level:])
			fmt.Fprintf(&b, `<h%d class="editor-heading-block">%s</h%d>`, level, convertInline(content), level)
			i++

		case strings.HasPrefix(trimmed, ">"):
			var quote []string
			for i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), ">") {
				q := strings.TrimPrefix(strings.TrimSpace(lines[i]), ">")
				quote = append(quote, strings.TrimSpace(q))
				i++
			}
			b.WriteString("<blockquote><p>")
			b.WriteString(convertInline(strings.Join(quote, " ")))
			b.WriteString("</p></blockquote>")

		case isTaskItem(trimmed):
			b.WriteString(`<ul class="task-list">`)
			for i < len(lines) && isTaskItem(strings.TrimSpace(lines[i])) {
				m := taskItemRe.FindStringSubmatch(strings.TrimSpace(lines[i]))
				checked := "false"
				if m[1] == "x" || m[1] == "X" {
					checked = "true"
				}
				fmt.Fprintf(&b, `<li data-checked="%s">%s</li>`, checked, convertInline(strings.TrimSpace(m[2])))
				i++
			}
			b.WriteString("</ul>")

		case isUnorderedItem(trimmed):
			b.WriteString("<ul>")
			for i < len(lines) {
				t := strings.TrimSpace(lines[i])
				if !isUnorderedItem(t) || isTaskItem(t) {
					break
				}
				fmt.Fprintf(&b, "<li>%s</li>", convertInline(strings.TrimSpace(t[2:])))
				i++
			}
			b.WriteString("</ul>")

		case isOrderedItem(trimmed):
			b.WriteString("<ol>")
			for i < len(lines) {
				t := strings.TrimSpace(lines[i])
				if !isOrderedItem(t) {
					break
				}
				m := orderedItemRe.FindStringSubmatch(t)
				fmt.Fprintf(&b, "<li>%s</li>", convertInline(strings.TrimSpace(m[1])))
				i++
			}
			b.WriteString("</ol>")

		default:
			// Paragraph — accumulate consecutive plain lines (joined with a space)
			// until a blank line or the start of another block.
			var para []string
			for i < len(lines) {
				t := strings.TrimSpace(lines[i])
				if t == "" || isBlockStart(t) {
					break
				}
				para = append(para, t)
				i++
			}
			b.WriteString("<p>")
			b.WriteString(convertInline(strings.Join(para, " ")))
			b.WriteString("</p>")
		}
	}

	return b.String()
}

// ---------------------------------------------------------------------------
// Arg structs (exported for MCP SDK JSON unmarshaling)
// ---------------------------------------------------------------------------

// FindMyWorkArgs are the arguments for the find_my_work tool.
type FindMyWorkArgs struct {
	Project    *string `json:"project,omitempty"`
	StateGroup *string `json:"state_group,omitempty"`
}

// GetWorkItemArgs are the arguments for the get_work_item tool.
type GetWorkItemArgs struct {
	Identifier string `json:"identifier"`
	Detail     string `json:"detail"`
}

// ListIntakeWorkItemsArgs are the arguments for the list_intake_work_items tool.
type ListIntakeWorkItemsArgs struct {
	Project string  `json:"project"`
	Status  *string `json:"status,omitempty"`
}

// GetIntakeWorkItemArgs are the arguments for the get_intake_work_item tool.
type GetIntakeWorkItemArgs struct {
	Identifier string `json:"identifier"`
}

// AcceptIntakeWorkItemArgs are the arguments for the accept_intake_work_item tool.
type AcceptIntakeWorkItemArgs struct {
	Identifier string `json:"identifier"`
}

// DeclineIntakeWorkItemArgs are the arguments for the decline_intake_work_item tool.
type DeclineIntakeWorkItemArgs struct {
	Identifier string  `json:"identifier"`
	Reason     *string `json:"reason,omitempty"`
}

// SnoozeIntakeWorkItemArgs are the arguments for the snooze_intake_work_item tool.
type SnoozeIntakeWorkItemArgs struct {
	Identifier  string `json:"identifier"`
	SnoozedTill string `json:"snoozed_till"`
}

// MarkIntakeDuplicateArgs are the arguments for the mark_intake_duplicate tool.
type MarkIntakeDuplicateArgs struct {
	Identifier  string `json:"identifier"`
	DuplicateTo string `json:"duplicate_to"`
}

// CreateIntakeWorkItemArgs are the arguments for the create_intake_work_item tool.
type CreateIntakeWorkItemArgs struct {
	Project     string `json:"project"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Priority    string `json:"priority,omitempty"`
}

// UpdateIntakeWorkItemArgs are the arguments for the update_intake_work_item tool.
// Pointer fields distinguish "not provided" from "set to empty".
type UpdateIntakeWorkItemArgs struct {
	Identifier  string  `json:"identifier"`
	Name        *string `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
	Priority    *string `json:"priority,omitempty"`
}

// ReportProgressArgs are the arguments for the report_progress tool.
type ReportProgressArgs struct {
	Identifier string  `json:"identifier"`
	Comment    string  `json:"comment"`
	State      *string `json:"state,omitempty"`
}

// SubmitForReviewArgs are the arguments for the submit_for_review tool.
type SubmitForReviewArgs struct {
	Identifier string `json:"identifier"`
	PRURL      string `json:"pr_url"`
	Comment    string `json:"comment"`
}

// AddCommentArgs are the arguments for the add_comment tool.
type AddCommentArgs struct {
	Identifier string `json:"identifier"`
	Body       string `json:"body"`
}

// SetRelationArgs are the arguments for the set_relation tool.
type SetRelationArgs struct {
	Identifier        string `json:"identifier"`
	RelationType      string `json:"relation_type"`
	RelatedIdentifier string `json:"related_identifier"`
}

// RemoveRelationArgs are the arguments for the remove_relation tool.
type RemoveRelationArgs struct {
	Identifier        string `json:"identifier"`
	RelatedIdentifier string `json:"related_identifier"`
}

// ListRelationsArgs are the arguments for the list_relations tool.
type ListRelationsArgs struct {
	Identifier string `json:"identifier"`
}

// FlexibleStringSlice is a []string that unmarshals from either a JSON array
// or a JSON string containing a JSON-encoded array (or a comma-separated
// list). This makes MCP tools robust against clients that serialise array
// arguments as strings.
type FlexibleStringSlice []string

// UnmarshalJSON implements json.Unmarshaler so FlexibleStringSlice accepts:
//   - a JSON array: ["a", "b"]
//   - a JSON string containing an array: "[\"a\", \"b\"]"
//   - a JSON string containing a comma-separated list: "a, b"
//   - null / empty string → empty slice
func (s *FlexibleStringSlice) UnmarshalJSON(data []byte) error {
	// 1. Trim whitespace and try as a JSON array first.
	d := bytes.TrimSpace(data)
	if len(d) > 0 && d[0] == '[' {
		var arr []string
		if err := json.Unmarshal(d, &arr); err != nil {
			return err
		}
		*s = FlexibleStringSlice(arr)
		return nil
	}

	// 2. Try as a JSON string.
	var raw string
	if err := json.Unmarshal(d, &raw); err != nil {
		// If it's not a valid JSON value at all, treat as empty.
		*s = nil
		return nil
	}

	raw = strings.TrimSpace(raw)
	if raw == "" {
		*s = nil
		return nil
	}

	// 3. If the string starts with '[', treat it as a JSON-encoded array.
	if len(raw) > 0 && raw[0] == '[' {
		var arr []string
		if err := json.Unmarshal([]byte(raw), &arr); err != nil {
			return err
		}
		*s = FlexibleStringSlice(arr)
		return nil
	}

	// 4. Otherwise, comma-split.
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	*s = FlexibleStringSlice(out)
	return nil
}

// Valid detail level constants for get_work_item.
// These are the canonical string values accepted by the tool schema enum.
const (
	DetailSummary           = "summary"
	DetailFull              = "full"
	DetailSummaryWithLabels = "summary_with_labels"
)

// ListProjectsArgs are the arguments for the list_projects tool.
type ListProjectsArgs struct {
}

// ListLabelsArgs are the arguments for the list_project_labels tool.
type ListLabelsArgs struct {
	Project string `json:"project"`
}

// ListStatesArgs are the arguments for the list_states tool.
type ListStatesArgs struct {
	Project string `json:"project"`
}

// ListModulesArgs are the arguments for the list_modules tool.
type ListModulesArgs struct {
	Project string `json:"project"`
}

// SetModuleArgs are the arguments for the set_module tool.
type SetModuleArgs struct {
	WorkItem string `json:"work_item"`
	Module   string `json:"module"`
}

// AddLabelArgs are the arguments for the add_label_to_work_item tool.
type AddLabelArgs struct {
	Identifier string `json:"identifier"`
	Label      string `json:"label"`
}

// RemoveLabelArgs are the arguments for the remove_label_from_work_item tool.
type RemoveLabelArgs struct {
	Identifier string `json:"identifier"`
	Label      string `json:"label"`
}

// ListCommentsArgs are the arguments for the list_comments tool.
type ListCommentsArgs struct {
	Identifier string `json:"identifier"`
}

// GetLastCommentArgs are the arguments for the get_last_comment tool.
type GetLastCommentArgs struct {
	Identifier string `json:"identifier"`
}

// AssignWorkItemArgs are the arguments for the assign_work_item tool.
type AssignWorkItemArgs struct {
	Identifier string              `json:"identifier"`
	Assignees  FlexibleStringSlice `json:"assignees"`
	Mode       string              `json:"mode,omitempty"`
}

// CreateTaskArgs are the arguments for the create_task tool.
type CreateTaskArgs struct {
	Project     string              `json:"project"`
	Name        string              `json:"name"`
	Description string              `json:"description,omitempty"`
	Priority    string              `json:"priority,omitempty"`
	Assignees   FlexibleStringSlice `json:"assignees,omitempty"`
	Labels      FlexibleStringSlice `json:"labels,omitempty"`
	Module      string              `json:"module,omitempty"`
	Parent      string              `json:"parent,omitempty"`
}

// ListWorkItemsArgs are the arguments for the list_work_items tool.
type ListWorkItemsArgs struct {
	Project    string              `json:"project"`
	StateGroup *string             `json:"state_group,omitempty"`
	Priority   *string             `json:"priority,omitempty"`
	Type       *string             `json:"type,omitempty"`
	Assignees  FlexibleStringSlice `json:"assignees,omitempty"`
	Labels     FlexibleStringSlice `json:"labels,omitempty"`
	State      *string             `json:"state,omitempty"`
	Module     *string             `json:"module,omitempty"`
	Limit      *int                `json:"limit,omitempty"`
}

// SearchWorkItemsArgs are the arguments for the search_work_items tool.
type SearchWorkItemsArgs struct {
	Query   string  `json:"query"`
	Project *string `json:"project,omitempty"`
	Limit   *int    `json:"limit,omitempty"`
}

// UpdateWorkItemArgs are the arguments for the update_work_item tool.
// All fields except Identifier are pointers so that nil means "omit from PATCH".
type UpdateWorkItemArgs struct {
	Identifier  string  `json:"identifier"`
	Name        *string `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
	Priority    *string `json:"priority,omitempty"`
	State       *string `json:"state,omitempty"`
	Module      *string `json:"module,omitempty"`
}

// SetParentArgs are the arguments for the set_parent tool.
type SetParentArgs struct {
	Identifier       string `json:"identifier"`
	ParentIdentifier string `json:"parent_identifier"`
}

// ClearParentArgs are the arguments for the clear_parent tool.
type ClearParentArgs struct {
	Identifier string `json:"identifier"`
}

// ListChildrenArgs are the arguments for the list_children tool.
type ListChildrenArgs struct {
	Identifier string `json:"identifier"`
}

// MoveWorkItemArgs are the arguments for the move_work_item tool.
type MoveWorkItemArgs struct {
	Identifier     string `json:"identifier"`
	TargetProject  string `json:"target_project"`
	DeleteOriginal bool   `json:"delete_original"`
}

// CreateProjectLabelArgs are the arguments for the create_project_label tool.
type CreateProjectLabelArgs struct {
	Project string `json:"project"`
	Name    string `json:"name"`
	Color   string `json:"color,omitempty"`
}

// UpdateProjectLabelArgs are the arguments for the update_project_label tool.
type UpdateProjectLabelArgs struct {
	Project string  `json:"project"`
	Label   string  `json:"label"`
	Name    *string `json:"name,omitempty"`
	Color   *string `json:"color,omitempty"`
}

// DeleteProjectLabelArgs are the arguments for the delete_project_label tool.
type DeleteProjectLabelArgs struct {
	Project string `json:"project"`
	Label   string `json:"label"`
	Confirm bool   `json:"confirm"`
}

// ProvisionStandardLabelsArgs are the arguments for the provision_standard_labels tool.
type ProvisionStandardLabelsArgs struct {
	Project string `json:"project"`
	DryRun  bool   `json:"dry_run"`
}

// CreateProjectArgs are the arguments for the create_project tool.
type CreateProjectArgs struct {
	Name        string `json:"name"`
	Identifier  string `json:"identifier"`
	Description string `json:"description,omitempty"`
	Network     *int   `json:"network,omitempty"`
	Emoji       string `json:"emoji,omitempty"`
	ProjectLead string `json:"project_lead,omitempty"`
}

// ListProjectMembersArgs are the arguments for the list_project_members tool.
type ListProjectMembersArgs struct {
	Project string `json:"project"`
}

// AddProjectMemberInput is a single member entry for the add_project_members
// tool: a workspace member (name, display name, email, or UUID) and the
// project role to grant (admin|member|guest or 20|15|5).
type AddProjectMemberInput struct {
	Member string `json:"member"`
	Role   string `json:"role"`
}

// AddProjectMembersArgs are the arguments for the add_project_members tool.
type AddProjectMembersArgs struct {
	Project string                  `json:"project"`
	Members []AddProjectMemberInput `json:"members"`
}

// commentOut is the YAML-serializable representation of a single comment,
// shared by list_comments and get_last_comment. Field order is fixed to
// author, created_at, body — matching the expected output shape.
type commentOut struct {
	Author    string `yaml:"author"`
	CreatedAt string `yaml:"created_at"`
	Body      string `yaml:"body"`
}

// formatCommentAuthor returns the best available human-readable author label
// for a comment, applying the priority: DisplayName → FirstName+LastName → "Unknown".
func formatCommentAuthor(c plane.Comment) string {
	author := c.ActorDetail.DisplayName
	if author == "" {
		author = strings.TrimSpace(c.ActorDetail.FirstName + " " + c.ActorDetail.LastName)
	}
	if author == "" {
		author = "Unknown"
	}
	return author
}

// makeCommentOut converts a plane.Comment to the YAML-ready commentOut struct.
func makeCommentOut(c plane.Comment) commentOut {
	return commentOut{
		Author:    formatCommentAuthor(c),
		CreatedAt: c.CreatedAt,
		Body:      plane.ConvertHTMLToMarkdown(c.CommentHTML),
	}
}

// ---------------------------------------------------------------------------
// Internal tool handler implementations (accept interfaces for testability)
// ---------------------------------------------------------------------------

// findMyWork implements the find_my_work tool logic.
func findMyWork(ctx context.Context, args FindMyWorkArgs, client planeClient, resolver planeResolver, formatter planeFormatter) (*mcp.CallToolResult, error) {
	callerID, err := resolver.GetCallerID(ctx)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get caller identity: %v", err)), nil
	}

	params := map[string]string{
		"assignees": callerID,
	}
	if args.StateGroup != nil && *args.StateGroup != "" {
		params["state_group"] = *args.StateGroup
	}

	var items []plane.WorkItem

	if args.Project != nil && *args.Project != "" {
		proj, err := resolver.ResolveProject(ctx, *args.Project)
		if err != nil {
			return toolError(fmt.Sprintf("failed to resolve project %q: %v", *args.Project, err)), nil
		}
		items, err = client.ListWorkItems(ctx, proj.ID, params)
		if err != nil {
			return toolError(fmt.Sprintf("failed to list work items: %v", err)), nil
		}
	} else {
		projects, err := client.ListProjects(ctx)
		if err != nil {
			return toolError(fmt.Sprintf("failed to list projects: %v", err)), nil
		}
		for _, proj := range projects {
			projectItems, err := client.ListWorkItems(ctx, proj.ID, params)
			if err != nil {
				log.Printf("warning: failed to list work items for project %s: %v", proj.ID, err)
				continue
			}
			items = append(items, projectItems...)
		}
	}

	if len(items) == 0 {
		return toolText("No work items found matching the criteria."), nil
	}

	yaml, err := formatter.FormatWorkItemsYAML(ctx, items, "summary")
	if err != nil {
		return toolError(fmt.Sprintf("failed to format work items: %v", err)), nil
	}

	return toolText(yaml), nil
}

// getWorkItem implements the get_work_item tool logic.
func getWorkItem(ctx context.Context, args GetWorkItemArgs, client planeClient, formatter planeFormatter) (*mcp.CallToolResult, error) {
	projIdentifier, seqID, err := parseIdentifier(args.Identifier)
	if err != nil {
		return toolError(err.Error()), nil
	}

	item, err := client.GetWorkItemByIdentifier(ctx, projIdentifier, seqID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get work item %s: %v", args.Identifier, err)), nil
	}

	detail := args.Detail
	if detail == "" {
		detail = DetailSummary
	}

	yaml, err := formatter.FormatWorkItemYAML(ctx, item, detail)
	if err != nil {
		return toolError(fmt.Sprintf("failed to format work item: %v", err)), nil
	}

	return toolText(yaml), nil
}

// parseIntakeStatusFilter validates the user-facing status filter while keeping
// the status comparison in the handler because Plane ignores ?status= on the
// intake list endpoint.
func parseIntakeStatusFilter(input string) (int, error) {
	return plane.ParseIntakeStatus(input)
}

// isNotFoundError also recognizes errors from test doubles and older clients
// that have not yet wrapped HTTP responses in plane.APIError.
func isNotFoundError(err error) bool {
	return plane.IsNotFoundError(err) || strings.Contains(strings.ToLower(err.Error()), "status 404")
}

// annotateIntakeItem resolves the identifier and probes the normal work-item
// endpoint so callers can distinguish accepted/visible records from records
// that remain intake-only. A 404 is an expected visibility result.
func annotateIntakeItem(ctx context.Context, item *plane.IntakeWorkItem, project *plane.Project, client planeClient) error {
	issue := item.UnderlyingIssue()
	if issue == nil {
		return nil
	}
	if issue.SequenceID > 0 && project.Identifier != "" {
		item.ResolvedIdentifier = fmt.Sprintf("%s-%d", project.Identifier, issue.SequenceID)
		normalItem, err := client.GetWorkItemByIdentifier(ctx, project.Identifier, issue.SequenceID)
		if err != nil {
			if isNotFoundError(err) {
				return nil
			}
			return fmt.Errorf("failed to check normal work-item visibility for %s: %w", item.ResolvedIdentifier, err)
		}
		item.VisibleInWorkItems = normalItem != nil
	}
	return nil
}

// annotateIntakeItems resolves all identifiers and uses one normal work-item
// list to annotate visibility for the entire Intake queue.
func annotateIntakeItems(ctx context.Context, items []plane.IntakeWorkItem, project *plane.Project, client planeClient) error {
	needsVisibility := false
	for i := range items {
		issue := items[i].UnderlyingIssue()
		if issue == nil {
			continue
		}
		if issue.SequenceID > 0 && project.Identifier != "" {
			items[i].ResolvedIdentifier = fmt.Sprintf("%s-%d", project.Identifier, issue.SequenceID)
			needsVisibility = true
		}
	}
	if !needsVisibility {
		return nil
	}

	normalItems, err := client.ListWorkItems(ctx, project.ID, nil)
	if err != nil {
		return fmt.Errorf("failed to check normal work-item visibility for project %s: %w", project.Identifier, err)
	}
	visibleBySequence := make(map[int]bool, len(normalItems))
	for _, item := range normalItems {
		visibleBySequence[item.SequenceID] = true
	}
	for i := range items {
		issue := items[i].UnderlyingIssue()
		if issue != nil {
			items[i].VisibleInWorkItems = visibleBySequence[issue.SequenceID]
		}
	}
	return nil
}

// listIntakeWorkItems implements the list_intake_work_items tool logic.
func listIntakeWorkItems(ctx context.Context, args ListIntakeWorkItemsArgs, client planeClient, resolver planeResolver, formatter planeFormatter) (*mcp.CallToolResult, error) {
	project, err := resolver.ResolveProject(ctx, args.Project)
	if err != nil {
		return toolError(fmt.Sprintf("failed to resolve project %q: %v", args.Project, err)), nil
	}

	items, err := client.ListIntakeWorkItems(ctx, project.ID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to list intake work items: %v", err)), nil
	}

	if args.Status != nil && strings.TrimSpace(*args.Status) != "" {
		status, err := parseIntakeStatusFilter(*args.Status)
		if err != nil {
			return toolError(err.Error()), nil
		}
		filtered := items[:0]
		for _, item := range items {
			if item.Status == status {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}

	if len(items) == 0 {
		return toolText("[]"), nil
	}

	if err := annotateIntakeItems(ctx, items, project, client); err != nil {
		return toolError(err.Error()), nil
	}

	yamlOut, err := formatter.FormatIntakeWorkItemsYAML(ctx, items)
	if err != nil {
		return toolError(fmt.Sprintf("failed to format intake work items: %v", err)), nil
	}
	return toolText(yamlOut), nil
}

// resolveActiveIntakeRecord parses a project-prefixed identifier, resolves the
// project, and locates the record in the active intake queue. Plane CE omits
// expired snoozed records from intake list responses, so those are reported as
// not found here.
func resolveActiveIntakeRecord(ctx context.Context, identifier string, client planeClient, resolver planeResolver) (*plane.Project, *plane.IntakeWorkItem, error) {
	projectIdentifier, sequenceID, err := parseIdentifier(identifier)
	if err != nil {
		return nil, nil, err
	}

	project, err := resolver.ResolveProject(ctx, projectIdentifier)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to resolve project %q: %w", projectIdentifier, err)
	}

	items, err := client.ListIntakeWorkItems(ctx, project.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list intake work items for %s: %w", identifier, err)
	}

	for i := range items {
		issue := items[i].UnderlyingIssue()
		if issue != nil && issue.SequenceID == sequenceID {
			return project, &items[i], nil
		}
	}
	return nil, nil, fmt.Errorf(
		"intake work item %s was not found in the active intake queue; Plane omits expired snoozed records from intake list responses",
		identifier,
	)
}

// getIntakeWorkItem implements identifier-based intake lookup. The list route
// resolves the sequence identifier to the underlying issue UUID; the detail
// route is then called with that UUID as required by Plane.
func getIntakeWorkItem(ctx context.Context, args GetIntakeWorkItemArgs, client planeClient, resolver planeResolver, formatter planeFormatter) (*mcp.CallToolResult, error) {
	project, matched, err := resolveActiveIntakeRecord(ctx, args.Identifier, client, resolver)
	if err != nil {
		return toolError(err.Error()), nil
	}

	issueID := matched.UnderlyingIssueID()
	if issueID == "" {
		return toolError(fmt.Sprintf("intake work item %s has no underlying issue UUID in the Plane response", args.Identifier)), nil
	}

	detail, err := client.GetIntakeWorkItem(ctx, project.ID, issueID)
	if err != nil {
		if isNotFoundError(err) {
			return toolError(fmt.Sprintf(
				"failed to get intake work item %s by underlying issue UUID %s: Plane returned 404; the record may be an expired snoozed item or no longer be visible",
				args.Identifier, issueID,
			)), nil
		}
		return toolError(fmt.Sprintf("failed to get intake work item %s: %v", args.Identifier, err)), nil
	}
	if detail == nil {
		return toolError(fmt.Sprintf("failed to get intake work item %s: Plane returned an empty response", args.Identifier)), nil
	}
	detail.ResolvedIdentifier = args.Identifier
	if detail.UnderlyingIssue() == nil {
		detail.Issue = matched.Issue
		detail.IssueDetail = matched.IssueDetail
	}
	if err := annotateIntakeItem(ctx, detail, project, client); err != nil {
		return toolError(err.Error()), nil
	}
	detail.ResolvedIdentifier = args.Identifier

	yamlOut, err := formatter.FormatIntakeWorkItemsYAML(ctx, []plane.IntakeWorkItem{*detail})
	if err != nil {
		return toolError(fmt.Sprintf("failed to format intake work item: %v", err)), nil
	}
	return toolText(yamlOut), nil
}

// defaultStateCause inspects the project's states to explain why an acceptance
// was not applied. Accepting moves the underlying issue to the project's
// default state; when none is configured Plane silently skips the move. An
// empty result means no cause was found.
func defaultStateCause(ctx context.Context, client planeClient, project *plane.Project) string {
	states, err := client.ListStates(ctx, project.ID)
	if err != nil {
		return fmt.Sprintf("could not inspect project %s states to confirm a default state is configured: %v", project.Identifier, err)
	}
	for _, state := range states {
		if state.Default {
			return ""
		}
	}
	return fmt.Sprintf("project %s has no default state configured; accepted items cannot move out of Triage", project.Identifier)
}

// verifyIntakeTransition re-reads the intake record after a PATCH and fails
// with a typed transition_not_applied error when Plane returned 2xx without
// applying the requested semantic state (status plus any extra fields).
func verifyIntakeTransition(ctx context.Context, client planeClient, project *plane.Project, identifier string, issueUUID string, body map[string]any) (*plane.IntakeWorkItem, error) {
	wantStatus, ok := body["status"].(int)
	if !ok {
		return nil, fmt.Errorf("internal error: transition body for %s has no integer status", identifier)
	}

	after, err := client.GetIntakeWorkItem(ctx, project.ID, issueUUID)
	if err != nil {
		return nil, fmt.Errorf("failed to verify intake transition for %s: %w", identifier, err)
	}
	if after == nil {
		return nil, fmt.Errorf("failed to verify intake transition for %s: Plane returned an empty response", identifier)
	}

	extraCauses := mismatchedIntakeExtras(after, body)
	if after.Status == wantStatus && len(extraCauses) == 0 {
		return after, nil
	}

	causes := []string{fmt.Sprintf(
		"the API token's role in project %s may be insufficient to modify Intake records; Plane returns HTTP 200 without applying unauthorized transitions",
		project.Identifier,
	)}
	causes = append(causes, extraCauses...)
	if wantStatus == plane.IntakeStatusAccepted {
		if cause := defaultStateCause(ctx, client, project); cause != "" {
			causes = append(causes, cause)
		}
	}
	return nil, &plane.TransitionNotAppliedError{
		Identifier: identifier,
		IssueUUID:  issueUUID,
		Requested:  plane.IntakeStatusName(wantStatus),
		Observed:   plane.IntakeStatusName(after.Status),
		Causes:     causes,
	}
}

// mismatchedIntakeExtras compares snoozed_till and duplicate_to expectations
// in the PATCH body against the re-read record, returning a likely-cause
// message per mismatch.
func mismatchedIntakeExtras(after *plane.IntakeWorkItem, body map[string]any) []string {
	var causes []string
	if want, ok := body["snoozed_till"].(string); ok {
		if after.SnoozedTill == nil || *after.SnoozedTill != want {
			causes = append(causes, "Plane accepted the request but did not store the requested snoozed_till value")
		}
	}
	if want, ok := body["duplicate_to"].(string); ok {
		if after.DuplicateTo == nil || *after.DuplicateTo != want {
			causes = append(causes, "Plane accepted the request but did not store the requested duplicate_to value")
		}
	}
	return causes
}

// executeIntakeTransition runs the shared triage pipeline: identifier
// resolution, side-effect-free body building, the idempotent short-circuit,
// pre-write side effects (only when a write will actually happen), PATCH via
// the underlying issue UUID, mandatory read-after-write verification,
// visibility annotation, and YAML formatting. buildBody may add
// action-specific fields (e.g. snoozed_till, duplicate_to) to the body;
// beforeWrite performs actions that must not fire on an idempotent no-op
// (e.g. decline reason comments).
func executeIntakeTransition(
	ctx context.Context,
	identifier string,
	targetStatus int,
	buildBody func(body map[string]any, project *plane.Project, matched *plane.IntakeWorkItem, issueUUID string) error,
	beforeWrite func(project *plane.Project, matched *plane.IntakeWorkItem, issueUUID string) error,
	client planeClient,
	resolver planeResolver,
	formatter planeFormatter,
) (*mcp.CallToolResult, error) {
	project, matched, err := resolveActiveIntakeRecord(ctx, identifier, client, resolver)
	if err != nil {
		return toolError(err.Error()), nil
	}

	issueUUID := matched.UnderlyingIssueID()
	if issueUUID == "" {
		return toolError(fmt.Sprintf("intake work item %s has no underlying issue UUID in the Plane response", identifier)), nil
	}

	body := map[string]any{"status": targetStatus}
	if buildBody != nil {
		if err := buildBody(body, project, matched, issueUUID); err != nil {
			return toolError(err.Error()), nil
		}
	}

	// Idempotent short-circuit: skip all writes when the record already
	// carries the requested semantic state.
	if matched.Status == targetStatus && len(mismatchedIntakeExtras(matched, body)) == 0 {
		matched.ResolvedIdentifier = identifier
		if err := annotateIntakeItem(ctx, matched, project, client); err != nil {
			return toolError(err.Error()), nil
		}
		yamlOut, err := formatter.FormatIntakeWorkItemsYAML(ctx, []plane.IntakeWorkItem{*matched})
		if err != nil {
			return toolError(fmt.Sprintf("failed to format intake work item %s: %v", identifier, err)), nil
		}
		return toolText(fmt.Sprintf(
			"No change needed: intake work item %s already has status %q with the requested values.\n\n%s",
			identifier, plane.IntakeStatusName(targetStatus), yamlOut,
		)), nil
	}

	if beforeWrite != nil {
		if err := beforeWrite(project, matched, issueUUID); err != nil {
			return toolError(err.Error()), nil
		}
	}

	if _, err := client.TransitionIntakeWorkItem(ctx, project.ID, issueUUID, body); err != nil {
		return toolError(fmt.Sprintf("failed to transition intake work item %s to %s: %v", identifier, plane.IntakeStatusName(targetStatus), err)), nil
	}

	verified, err := verifyIntakeTransition(ctx, client, project, identifier, issueUUID, body)
	if err != nil {
		return toolError(err.Error()), nil
	}

	verified.ResolvedIdentifier = identifier
	if verified.UnderlyingIssue() == nil {
		verified.Issue = matched.Issue
		verified.IssueDetail = matched.IssueDetail
	}
	if err := annotateIntakeItem(ctx, verified, project, client); err != nil {
		return toolError(err.Error()), nil
	}
	verified.ResolvedIdentifier = identifier

	yamlOut, err := formatter.FormatIntakeWorkItemsYAML(ctx, []plane.IntakeWorkItem{*verified})
	if err != nil {
		return toolError(fmt.Sprintf("failed to format intake work item %s: %v", identifier, err)), nil
	}
	return toolText(yamlOut), nil
}

// acceptIntakeWorkItem implements the accept_intake_work_item tool logic.
func acceptIntakeWorkItem(ctx context.Context, args AcceptIntakeWorkItemArgs, client planeClient, resolver planeResolver, formatter planeFormatter) (*mcp.CallToolResult, error) {
	return executeIntakeTransition(ctx, args.Identifier, plane.IntakeStatusAccepted, nil, nil, client, resolver, formatter)
}

// declineIntakeWorkItem implements the decline_intake_work_item tool logic.
// The optional reason is recorded as a comment on the underlying work item
// because the Intake PATCH endpoint has no reason field. The comment is a
// pre-write side effect: it never fires when the action short-circuits
// idempotently on an already-declined record.
func declineIntakeWorkItem(ctx context.Context, args DeclineIntakeWorkItemArgs, client planeClient, resolver planeResolver, formatter planeFormatter) (*mcp.CallToolResult, error) {
	beforeWrite := func(project *plane.Project, _ *plane.IntakeWorkItem, issueUUID string) error {
		reason := strings.TrimSpace(coalesceString(args.Reason))
		if reason == "" {
			return nil
		}
		comment := fmt.Sprintf("Declined via decline_intake_work_item: %s", reason)
		if err := client.CreateWorkItemComment(ctx, project.ID, issueUUID, comment); err != nil {
			return fmt.Errorf("failed to record the decline reason as a comment on %s: %v; the record was NOT declined", args.Identifier, err)
		}
		return nil
	}
	return executeIntakeTransition(ctx, args.Identifier, plane.IntakeStatusDeclined, nil, beforeWrite, client, resolver, formatter)
}

// coalesceString returns the pointed-to string or "" when nil.
func coalesceString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// parseSnoozedTill validates an RFC3339 snooze deadline and rejects timestamps
// that are already expired: Plane CE hides expired-snoozed records from both
// list and detail routes, so creating one would strand it beyond tool reach.
func parseSnoozedTill(input string) (time.Time, error) {
	deadline, err := time.Parse(time.RFC3339, strings.TrimSpace(input))
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid snoozed_till %q: must be an RFC3339 timestamp (e.g. 2026-08-29T20:42:39Z)", input)
	}
	if !deadline.After(time.Now()) {
		return time.Time{}, fmt.Errorf("expired snoozed_till %s: use a future timestamp; Plane hides expired snoozed records from the API entirely", deadline.Format(time.RFC3339))
	}
	return deadline, nil
}

// snoozeIntakeWorkItem implements the snooze_intake_work_item tool logic.
func snoozeIntakeWorkItem(ctx context.Context, args SnoozeIntakeWorkItemArgs, client planeClient, resolver planeResolver, formatter planeFormatter) (*mcp.CallToolResult, error) {
	deadline, err := parseSnoozedTill(args.SnoozedTill)
	if err != nil {
		return toolError(err.Error()), nil
	}
	preflight := func(body map[string]any, _ *plane.Project, _ *plane.IntakeWorkItem, _ string) error {
		body["snoozed_till"] = deadline.UTC().Format(time.RFC3339)
		return nil
	}
	return executeIntakeTransition(ctx, args.Identifier, plane.IntakeStatusSnoozed, preflight, nil, client, resolver, formatter)
}

// markIntakeDuplicate implements the mark_intake_duplicate tool logic. The
// canonical target is resolved from its own project-prefixed identifier — the
// prefix selects the target project — to its underlying issue UUID; the
// target itself is never modified.
func markIntakeDuplicate(ctx context.Context, args MarkIntakeDuplicateArgs, client planeClient, resolver planeResolver, formatter planeFormatter) (*mcp.CallToolResult, error) {
	buildBody := func(body map[string]any, _ *plane.Project, matched *plane.IntakeWorkItem, _ string) error {
		targetProjectIdentifier, targetSequenceID, err := parseIdentifier(args.DuplicateTo)
		if err != nil {
			return fmt.Errorf("invalid duplicate_to: %v", err)
		}

		targetProject, err := resolver.ResolveProject(ctx, targetProjectIdentifier)
		if err != nil {
			return fmt.Errorf("failed to resolve duplicate target project %q: %v", targetProjectIdentifier, err)
		}

		target, err := client.GetWorkItemByIdentifier(ctx, targetProject.Identifier, targetSequenceID)
		if err != nil {
			if isNotFoundError(err) {
				return fmt.Errorf("duplicate target %s was not found in project %s; provide an existing canonical work item", args.DuplicateTo, targetProject.Identifier)
			}
			return fmt.Errorf("failed to resolve duplicate target %s: %v", args.DuplicateTo, err)
		}
		if target == nil || target.ID == "" {
			return fmt.Errorf("duplicate target %s resolved to an empty work item; provide an existing canonical work item", args.DuplicateTo)
		}
		if target.ID == matched.UnderlyingIssueID() {
			return fmt.Errorf("cannot mark intake work item %s as a duplicate of itself", args.Identifier)
		}

		body["duplicate_to"] = target.ID
		return nil
	}
	return executeIntakeTransition(ctx, args.Identifier, plane.IntakeStatusDuplicate, buildBody, nil, client, resolver, formatter)
}

// ---------------------------------------------------------------------------
// Intake submission & enrichment (AGENT-179)
// ---------------------------------------------------------------------------

// validIntakePriorities mirrors Plane's server-side validation of the issue
// priority field so callers get a clean error without burning a request.
var validIntakePriorities = map[string]bool{
	"urgent": true,
	"high":   true,
	"medium": true,
	"low":    true,
	"none":   true,
}

// normalizeIntakePriority lowercases and validates an optional user-supplied
// priority, returning the canonical value or an error.
func normalizeIntakePriority(input string) (string, error) {
	priority := strings.ToLower(strings.TrimSpace(input))
	if !validIntakePriorities[priority] {
		return "", fmt.Errorf("invalid priority %q: use urgent, high, medium, low, or none", input)
	}
	return priority, nil
}

// deriveIntakeIdentifier builds the canonical project-prefixed identifier for
// an intake record's underlying issue using the resolved project. The result
// must parse as a canonical PROJECT-N identifier; anything else returns ""
// so callers fail closed instead of emitting unusable identifiers.
func deriveIntakeIdentifier(project *plane.Project, item *plane.IntakeWorkItem) string {
	issue := item.UnderlyingIssue()
	if project == nil || issue == nil || issue.SequenceID <= 0 {
		return ""
	}
	identifier := fmt.Sprintf("%s-%d", strings.TrimSpace(project.Identifier), issue.SequenceID)
	if _, _, err := parseIdentifier(identifier); err != nil {
		return ""
	}
	return identifier
}

// reconcileCreatedIntake fills in expanded issue data missing from the POST
// response by matching the new record in a fresh Intake list read. Plane's
// intake serializer always returns the underlying issue UUID, but the sequence
// id needed for the canonical identifier may only be available expanded.
func reconcileCreatedIntake(ctx context.Context, created *plane.IntakeWorkItem, project *plane.Project, client planeClient) error {
	if deriveIntakeIdentifier(project, created) != "" {
		return nil
	}
	items, err := client.ListIntakeWorkItems(ctx, project.ID)
	if err != nil {
		return fmt.Errorf("intake work item was created (id %s) but could not be confirmed in the queue to resolve its identifier: %v", created.ID, err)
	}
	for i := range items {
		if items[i].ID == created.ID {
			*created = items[i]
			return nil
		}
	}
	return fmt.Errorf("intake work item was created (id %s) but was not found in a fresh queue read to resolve its identifier; it may have been moved out of Triage already", created.ID)
}

// createIntakeWorkItem implements the create_intake_work_item tool logic.
// Submission goes directly into Triage (status -2 pending, source IN_APP) via
// the dedicated Intake endpoint — create_task is intentionally not overloaded
// so the human-triage boundary stays visible.
func createIntakeWorkItem(ctx context.Context, args CreateIntakeWorkItemArgs, client planeClient, resolver planeResolver, formatter planeFormatter) (*mcp.CallToolResult, error) {
	project, err := resolver.ResolveProject(ctx, args.Project)
	if err != nil {
		return toolError(fmt.Sprintf("failed to resolve project %q: %v", args.Project, err)), nil
	}

	name := strings.TrimSpace(args.Name)
	if name == "" {
		return toolError("name is required: provide a short idea title"), nil
	}

	issue := map[string]any{"name": name}
	if desc := strings.TrimSpace(args.Description); desc != "" {
		issue["description_html"] = convertDescriptionToHTML(desc)
	}
	if args.Priority != "" {
		priority, err := normalizeIntakePriority(args.Priority)
		if err != nil {
			return toolError(err.Error()), nil
		}
		if priority != "none" {
			issue["priority"] = priority
		}
	}

	created, err := client.CreateIntakeWorkItem(ctx, project.ID, issue)
	if err != nil {
		return toolError(fmt.Sprintf("failed to create intake work item: %v", err)), nil
	}
	if created == nil || created.ID == "" {
		return toolError("failed to create intake work item: Plane returned an empty response"), nil
	}
	created.ResolvedIdentifier = deriveIntakeIdentifier(project, created)
	if created.ResolvedIdentifier == "" {
		if err := reconcileCreatedIntake(ctx, created, project, client); err != nil {
			return toolError(err.Error()), nil
		}
		created.ResolvedIdentifier = deriveIntakeIdentifier(project, created)
	}
	// Fail closed on the advertised output contract: both identifiers plus
	// canonical pending status and IN_APP attribution must be established,
	// otherwise report the response as unusable rather than a success.
	if err := validateCreatedIntake(created); err != nil {
		return toolError(fmt.Sprintf("intake work item creation returned an unexpected record: %v", err)), nil
	}

	yamlOut, err := formatter.FormatIntakeWorkItemsYAML(ctx, []plane.IntakeWorkItem{*created})
	if err != nil {
		return toolError(fmt.Sprintf("failed to format created intake work item: %v", err)), nil
	}
	return toolText(yamlOut), nil
}

// validateCreatedIntake enforces the creation output contract: a usable
// underlying issue UUID, a derivable canonical identifier, pending status,
// and IN_APP source attribution.
func validateCreatedIntake(created *plane.IntakeWorkItem) error {
	if created.UnderlyingIssueID() == "" {
		return fmt.Errorf("no underlying issue UUID in the Plane response; cannot return the advertised issue identifier")
	}
	if created.ResolvedIdentifier == "" {
		return fmt.Errorf("could not derive the canonical identifier from the Plane response")
	}
	if created.Status != plane.IntakeStatusPending {
		return fmt.Errorf("expected canonical pending status, got %q", plane.IntakeStatusName(created.Status))
	}
	if created.Source != "IN_APP" {
		return fmt.Errorf("expected IN_APP source attribution, got %q", created.Source)
	}
	return nil
}

// verifyIntakeEnrichment re-reads the intake record after a PATCH carrying
// nested issue enrichment fields and fails with a typed enrichment_not_applied
// error when Plane returned 2xx without storing every requested field (the
// intake serializer silently drops unsupported fields) or when the update
// unexpectedly changed the triage status.
func verifyIntakeEnrichment(ctx context.Context, client planeClient, project *plane.Project, identifier string, issueUUID string, priorStatus int, fields map[string]any) (*plane.IntakeWorkItem, error) {
	after, err := client.GetIntakeWorkItem(ctx, project.ID, issueUUID)
	if err != nil {
		return nil, fmt.Errorf("failed to verify intake update for %s: %w", identifier, err)
	}
	if after == nil {
		return nil, fmt.Errorf("failed to verify intake update for %s: Plane returned an empty response", identifier)
	}

	var ignored []string
	issue := after.UnderlyingIssue()
	if want, ok := fields["name"].(string); ok && (issue == nil || issue.Name != want) {
		ignored = append(ignored, "name")
	}
	if want, ok := fields["priority"].(string); ok && (issue == nil || issue.Priority != want) {
		ignored = append(ignored, "priority")
	}
	if want, ok := fields["description_html"].(string); ok && (issue == nil || issue.DescriptionHTML != want) {
		ignored = append(ignored, "description")
	}
	statusChanged := after.Status != priorStatus

	if len(ignored) == 0 && !statusChanged {
		return after, nil
	}

	causes := []string{fmt.Sprintf(
		"the API token's role in project %s may be insufficient to modify Intake records; Plane returns HTTP 200 without applying unauthorized changes",
		project.Identifier,
	)}
	if len(ignored) > 0 {
		causes = append(causes, "Plane's Intake endpoint silently drops unsupported issue fields; the supported enrichment fields are name, description, and priority")
	}
	if statusChanged {
		causes = append(causes, fmt.Sprintf("the update changed the triage status from %q to %q; enrichment must not alter triage state", plane.IntakeStatusName(priorStatus), plane.IntakeStatusName(after.Status)))
	}
	return nil, &plane.EnrichmentNotAppliedError{
		Identifier:    identifier,
		IssueUUID:     issueUUID,
		IgnoredFields: ignored,
		StatusChanged: statusChanged,
		Causes:        causes,
	}
}

// updateIntakeWorkItem implements the update_intake_work_item tool logic.
// Enrichment PATCHes nested issue fields through the same intake detail route
// used by triage actions, then verifies every requested field was stored.
func updateIntakeWorkItem(ctx context.Context, args UpdateIntakeWorkItemArgs, client planeClient, resolver planeResolver, formatter planeFormatter) (*mcp.CallToolResult, error) {
	if args.Name == nil && args.Description == nil && args.Priority == nil {
		return toolError("nothing to update: provide at least one of name, description, or priority"), nil
	}

	fields := map[string]any{}
	if args.Name != nil {
		name := strings.TrimSpace(*args.Name)
		if name == "" {
			return toolError("name cannot be empty; omit the field to keep the current title"), nil
		}
		fields["name"] = name
	}
	if args.Description != nil {
		fields["description_html"] = convertDescriptionToHTML(strings.TrimSpace(*args.Description))
	}
	if args.Priority != nil {
		priority, err := normalizeIntakePriority(*args.Priority)
		if err != nil {
			return toolError(err.Error()), nil
		}
		fields["priority"] = priority
	}

	project, matched, err := resolveActiveIntakeRecord(ctx, args.Identifier, client, resolver)
	if err != nil {
		return toolError(err.Error()), nil
	}

	issueUUID := matched.UnderlyingIssueID()
	if issueUUID == "" {
		return toolError(fmt.Sprintf("intake work item %s has no underlying issue UUID in the Plane response", args.Identifier)), nil
	}

	// Re-read the detail record before any decision: the queue list snapshot
	// can be stale, and both the pending-status gate and the no-op decision
	// must reflect current state, not a prior read.
	currentRec, err := client.GetIntakeWorkItem(ctx, project.ID, issueUUID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to read current state of intake work item %s: %v", args.Identifier, err)), nil
	}
	if currentRec == nil {
		return toolError(fmt.Sprintf("failed to read current state of intake work item %s: Plane returned an empty response", args.Identifier)), nil
	}

	// Enrichment is restricted to pending records awaiting disposition; a
	// disposed record must be re-opened through triage instead. Plane's API
	// provides no conditional-write primitive, so this gate cannot be made
	// atomic with the write below; a concurrent triage transition between
	// this check and the PATCH is detected by the mandatory post-write
	// verification and reported as an error rather than silently accepted.
	if currentRec.Status != plane.IntakeStatusPending {
		return toolError(fmt.Sprintf(
			"intake work item %s has status %q; enrichment is restricted to pending Intake items awaiting disposition",
			args.Identifier, plane.IntakeStatusName(currentRec.Status),
		)), nil
	}

	// Always issue the idempotent PATCH: every success path therefore flows
	// through read-after-write verification, so no response can claim a
	// verified outcome based on pre-write reads alone.

	if _, err := client.TransitionIntakeWorkItem(ctx, project.ID, issueUUID, map[string]any{"issue": fields}); err != nil {
		return toolError(fmt.Sprintf("failed to update intake work item %s: %v", args.Identifier, err)), nil
	}

	verified, err := verifyIntakeEnrichment(ctx, client, project, args.Identifier, issueUUID, currentRec.Status, fields)
	if err != nil {
		return toolError(err.Error()), nil
	}

	verified.ResolvedIdentifier = args.Identifier
	if verified.UnderlyingIssue() == nil {
		verified.Issue = matched.Issue
		verified.IssueDetail = matched.IssueDetail
	}
	if err := annotateIntakeItem(ctx, verified, project, client); err != nil {
		return toolError(err.Error()), nil
	}
	verified.ResolvedIdentifier = args.Identifier

	yamlOut, err := formatter.FormatIntakeWorkItemsYAML(ctx, []plane.IntakeWorkItem{*verified})
	if err != nil {
		return toolError(fmt.Sprintf("failed to format intake work item %s: %v", args.Identifier, err)), nil
	}
	return toolText(yamlOut), nil
}

// listComments implements the list_comments tool logic.
func listComments(ctx context.Context, args ListCommentsArgs, client planeClient) (*mcp.CallToolResult, error) {
	projIdentifier, seqID, err := parseIdentifier(args.Identifier)
	if err != nil {
		return toolError(err.Error()), nil
	}

	item, err := client.GetWorkItemByIdentifier(ctx, projIdentifier, seqID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get work item %s: %v", args.Identifier, err)), nil
	}

	projectID := getProjectID(item.Project)
	workItemID := item.ID

	comments, err := client.ListComments(ctx, projectID, workItemID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to list comments: %v", err)), nil
	}

	if len(comments) == 0 {
		yamlBytes, _ := yaml.Marshal([]commentOut{})
		return toolText(string(yamlBytes)), nil
	}

	// Sort by CreatedAt ascending (parsed as time for robustness).
	sort.Slice(comments, func(i, j int) bool {
		ti, errI := time.Parse(time.RFC3339, comments[i].CreatedAt)
		tj, errJ := time.Parse(time.RFC3339, comments[j].CreatedAt)
		if errI != nil || errJ != nil {
			// Fall back to lexicographic comparison on parse failure.
			return comments[i].CreatedAt < comments[j].CreatedAt
		}
		return ti.Before(tj)
	})

	out := make([]commentOut, len(comments))
	for i, c := range comments {
		out[i] = makeCommentOut(c)
	}

	yamlBytes, err := yaml.Marshal(out)
	if err != nil {
		return toolError(fmt.Sprintf("failed to marshal comments: %v", err)), nil
	}

	return toolText(string(yamlBytes)), nil
}

// getLastComment implements the get_last_comment tool logic.
func getLastComment(ctx context.Context, args GetLastCommentArgs, client planeClient) (*mcp.CallToolResult, error) {
	projIdentifier, seqID, err := parseIdentifier(args.Identifier)
	if err != nil {
		return toolError(err.Error()), nil
	}

	item, err := client.GetWorkItemByIdentifier(ctx, projIdentifier, seqID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get work item %s: %v", args.Identifier, err)), nil
	}

	comment, err := client.GetLastComment(ctx, getProjectID(item.Project), item.ID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to fetch last comment for %s: %v", args.Identifier, err)), nil
	}

	if comment == nil {
		return toolText("null"), nil
	}

	// Serialize a single commentOut so the YAML field order (author, created_at,
	// body) matches list_comments.
	d, err := yaml.Marshal(makeCommentOut(*comment))
	if err != nil {
		return toolError(fmt.Sprintf("failed to marshal comment to yaml: %v", err)), nil
	}

	return toolText(string(d)), nil
}

// reportProgress implements the report_progress tool logic.
func reportProgress(ctx context.Context, args ReportProgressArgs, client planeClient, resolver planeResolver) (*mcp.CallToolResult, error) {
	projIdentifier, seqID, err := parseIdentifier(args.Identifier)
	if err != nil {
		return toolError(err.Error()), nil
	}

	item, err := client.GetWorkItemByIdentifier(ctx, projIdentifier, seqID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get work item %s: %v", args.Identifier, err)), nil
	}

	projectID := getProjectID(item.Project)

	if args.Comment != "" {
		if err := client.CreateWorkItemComment(ctx, projectID, item.ID, args.Comment); err != nil {
			return toolError(fmt.Sprintf("failed to post comment: %v", err)), nil
		}
	}

	if args.State != nil && *args.State != "" {
		state, err := resolver.ResolveState(ctx, projectID, *args.State)
		if err != nil {
			return toolError(fmt.Sprintf("failed to resolve state %q: %v", *args.State, err)), nil
		}
		if _, err := client.UpdateWorkItem(ctx, projectID, item.ID, map[string]any{"state": state.ID}); err != nil {
			return toolError(fmt.Sprintf("failed to update work item state: %v", err)), nil
		}
		return toolText(fmt.Sprintf("Progress reported on %s; state updated to %s.", args.Identifier, state.Name)), nil
	}

	return toolText(fmt.Sprintf("Progress reported on %s.", args.Identifier)), nil
}

// addComment implements the add_comment tool logic.
func addComment(ctx context.Context, args AddCommentArgs, client planeClient) (*mcp.CallToolResult, error) {
	projIdentifier, seqID, err := parseIdentifier(args.Identifier)
	if err != nil {
		return toolError(err.Error()), nil
	}

	item, err := client.GetWorkItemByIdentifier(ctx, projIdentifier, seqID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get work item %s: %v", args.Identifier, err)), nil
	}

	projectID := getProjectID(item.Project)

	// If the body is already HTML (starts with a valid tag), pass it through directly
	// so that tags like <p>, <strong>, <ul> etc. are not entity-escaped by the Markdown
	// converter. Non-tag uses of '<' (e.g. "I <3 this", "arrow <- here") are correctly
	// rejected by plane.IsHTMLTag and still go through the Markdown path, which escapes them.
	var commentHTML string
	if plane.IsHTMLTag(args.Body) {
		commentHTML = args.Body
	} else {
		commentHTML = convertDescriptionToHTML(args.Body)
	}
	if err := client.CreateWorkItemComment(ctx, projectID, item.ID, commentHTML); err != nil {
		return toolError(fmt.Sprintf("failed to add comment: %v", err)), nil
	}

	return toolText(fmt.Sprintf("Comment added to %s.", args.Identifier)), nil
}

// submitForReview implements the submit_for_review tool logic.
func submitForReview(ctx context.Context, args SubmitForReviewArgs, client planeClient, resolver planeResolver) (*mcp.CallToolResult, error) {
	projIdentifier, seqID, err := parseIdentifier(args.Identifier)
	if err != nil {
		return toolError(err.Error()), nil
	}

	item, err := client.GetWorkItemByIdentifier(ctx, projIdentifier, seqID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get work item %s: %v", args.Identifier, err)), nil
	}

	projectID := getProjectID(item.Project)

	inReviewState, err := resolver.ResolveState(ctx, projectID, "In Review")
	if err != nil {
		return toolError(fmt.Sprintf(
			"failed to find 'In Review' state for project %s: %v — state names are workspace-specific; verify the state exists",
			projectID, err,
		)), nil
	}

	if err := client.CreateWorkItemLink(ctx, projectID, item.ID, args.PRURL, "PR"); err != nil {
		return toolError(fmt.Sprintf("failed to attach PR link: %v", err)), nil
	}

	comment := args.Comment
	if comment == "" {
		comment = "PR submitted for review: " + args.PRURL
	}

	if err := client.CreateWorkItemComment(ctx, projectID, item.ID, comment); err != nil {
		return toolError(fmt.Sprintf("failed to post comment: %v", err)), nil
	}

	if _, err := client.UpdateWorkItem(ctx, projectID, item.ID, map[string]any{"state": inReviewState.ID}); err != nil {
		return toolError(fmt.Sprintf("failed to update work item state to 'In Review': %v", err)), nil
	}

	return toolText(fmt.Sprintf(
		"Work item %s has been moved to 'In Review' and PR link attached: %s",
		args.Identifier, args.PRURL,
	)), nil
}

// validRelationTypes defines the accepted relation type strings.
var validRelationTypes = map[string]bool{
	"blocking":      true,
	"blocked_by":    true,
	"duplicate":     true,
	"relates_to":    true,
	"start_after":   true,
	"start_before":  true,
	"finish_after":  true,
	"finish_before": true,
}

// setRelation implements the set_relation tool logic.
func setRelation(ctx context.Context, args SetRelationArgs, client planeClient) (*mcp.CallToolResult, error) {
	if !validRelationTypes[args.RelationType] {
		return toolError(fmt.Sprintf("invalid relation_type %q: must be one of blocking, blocked_by, duplicate, relates_to, start_after, start_before, finish_after, finish_before", args.RelationType)), nil
	}

	// Resolve source work item
	srcProj, srcSeq, err := parseIdentifier(args.Identifier)
	if err != nil {
		return toolError(err.Error()), nil
	}
	srcItem, err := client.GetWorkItemByIdentifier(ctx, srcProj, srcSeq)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get work item %s: %v", args.Identifier, err)), nil
	}

	// Resolve related work item
	relProj, relSeq, err := parseIdentifier(args.RelatedIdentifier)
	if err != nil {
		return toolError(err.Error()), nil
	}
	relItem, err := client.GetWorkItemByIdentifier(ctx, relProj, relSeq)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get work item %s: %v", args.RelatedIdentifier, err)), nil
	}

	err = client.CreateWorkItemRelation(ctx, getProjectID(srcItem.Project), srcItem.ID, args.RelationType, []string{relItem.ID})
	if err != nil {
		return toolError(fmt.Sprintf("failed to create relation: %v", err)), nil
	}

	return toolText(fmt.Sprintf("Relation %s set: %s -> %s", args.RelationType, args.Identifier, args.RelatedIdentifier)), nil
}

// removeRelation implements the remove_relation tool logic.
//
// AGENT-79: The Plane public API exposes no relation-removal endpoint for API-key
// authentication. The v1 /relations/ route is GET/POST only (no DELETE), and the
// app-level /remove-relation/ route requires session-cookie auth the MCP server
// does not hold (returns 401). The official Plane MCP server ships no removal tool
// for the same reason. We therefore fail fast with a clear, actionable error
// rather than make a request that cannot succeed.
func removeRelation(_ context.Context, _ RemoveRelationArgs, _ planeClient) (*mcp.CallToolResult, error) {
	return toolError("remove_relation is not supported: the Plane API provides no relation-removal endpoint for API-key authentication. Remove the relation from the Plane web UI instead."), nil
}

// listRelations implements the list_relations tool logic.
func listRelations(ctx context.Context, args ListRelationsArgs, client planeClient) (*mcp.CallToolResult, error) {
	// Resolve the work item
	srcProj, srcSeq, err := parseIdentifier(args.Identifier)
	if err != nil {
		return toolError(err.Error()), nil
	}
	srcItem, err := client.GetWorkItemByIdentifier(ctx, srcProj, srcSeq)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get work item %s: %v", args.Identifier, err)), nil
	}

	relations, err := client.ListWorkItemRelations(ctx, getProjectID(srcItem.Project), srcItem.ID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to list relations: %v", err)), nil
	}
	if relations == nil {
		return toolError("relations data is missing or empty"), nil
	}

	// Build a project ID -> identifier map from all projects
	projects, err := client.ListProjects(ctx)
	if err != nil {
		return toolError(fmt.Sprintf("failed to list projects: %v", err)), nil
	}
	projectIDToIdentifier := make(map[string]string)
	for _, p := range projects {
		projectIDToIdentifier[p.ID] = p.Identifier
	}

	// Relation types in display order
	type relGroup struct {
		Label string
		Items []plane.RelationItem
	}
	groups := []relGroup{
		{"blocking", relations.Blocking},
		{"blocked_by", relations.BlockedBy},
		{"duplicate", relations.Duplicate},
		{"relates_to", relations.RelatesTo},
		{"start_after", relations.StartAfter},
		{"start_before", relations.StartBefore},
		{"finish_after", relations.FinishAfter},
		{"finish_before", relations.FinishBefore},
	}

	var b strings.Builder
	fmt.Fprintf(&b, "relations for %s:\n", args.Identifier)

	for _, g := range groups {
		if len(g.Items) == 0 {
			continue
		}
		fmt.Fprintf(&b, "%s:\n", g.Label)
		for _, ri := range g.Items {
			// Fetch the related work item to get its name and sequence_id
			projID := ri.ProjectID
			if projID == "" {
				projID = getProjectID(srcItem.Project)
			}
			relatedItem, err := client.GetWorkItem(ctx, projID, ri.IssueID)
			if err != nil {
				// Fallback: just show the UUID
				fmt.Fprintf(&b, "  - identifier: %s\n    name: (unknown)\n", ri.IssueID)
				continue
			}
			identifier := projectIDToIdentifier[projID]
			if identifier == "" {
				identifier = projID
			}
			fmt.Fprintf(&b, "  - identifier: %s-%d\n    name: %s\n", identifier, relatedItem.SequenceID, relatedItem.Name)
		}
	}

	return toolText(strings.TrimSpace(b.String())), nil
}

// setParent implements the set_parent tool logic.
// It sets the parent of a work item to another work item.
func setParent(ctx context.Context, args SetParentArgs, client planeClient) (*mcp.CallToolResult, error) {
	// Resolve child work item
	childProj, childSeq, err := parseIdentifier(args.Identifier)
	if err != nil {
		return toolError(err.Error()), nil
	}
	childItem, err := client.GetWorkItemByIdentifier(ctx, childProj, childSeq)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get work item %s: %v", args.Identifier, err)), nil
	}

	// Resolve parent work item
	parentProj, parentSeq, err := parseIdentifier(args.ParentIdentifier)
	if err != nil {
		return toolError(err.Error()), nil
	}
	parentItem, err := client.GetWorkItemByIdentifier(ctx, parentProj, parentSeq)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get parent work item %s: %v", args.ParentIdentifier, err)), nil
	}

	_, err = client.UpdateWorkItem(ctx, getProjectID(childItem.Project), childItem.ID, map[string]any{"parent": parentItem.ID})
	if err != nil {
		return toolError(fmt.Sprintf("failed to set parent: %v", err)), nil
	}

	return toolText(fmt.Sprintf("Parent %s set for %s.", args.ParentIdentifier, args.Identifier)), nil
}

// clearParent implements the clear_parent tool logic.
// It removes the parent reference from a work item.
func clearParent(ctx context.Context, args ClearParentArgs, client planeClient) (*mcp.CallToolResult, error) {
	proj, seq, err := parseIdentifier(args.Identifier)
	if err != nil {
		return toolError(err.Error()), nil
	}
	item, err := client.GetWorkItemByIdentifier(ctx, proj, seq)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get work item %s: %v", args.Identifier, err)), nil
	}

	_, err = client.UpdateWorkItem(ctx, getProjectID(item.Project), item.ID, map[string]any{"parent": nil})
	if err != nil {
		return toolError(fmt.Sprintf("failed to clear parent: %v", err)), nil
	}

	return toolText(fmt.Sprintf("Parent cleared for %s.", args.Identifier)), nil
}

// listChildren implements the list_children tool logic.
// It returns the children (sub-issues) of a work item as a YAML list.
func listChildren(ctx context.Context, args ListChildrenArgs, client planeClient) (*mcp.CallToolResult, error) {
	proj, seq, err := parseIdentifier(args.Identifier)
	if err != nil {
		return toolError(err.Error()), nil
	}
	parentItem, err := client.GetWorkItemByIdentifier(ctx, proj, seq)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get work item %s: %v", args.Identifier, err)), nil
	}

	// Build a project ID -> identifier map from all projects
	projects, err := client.ListProjects(ctx)
	if err != nil {
		return toolError(fmt.Sprintf("failed to list projects: %v", err)), nil
	}
	projectIDToIdentifier := make(map[string]string)
	for _, p := range projects {
		projectIDToIdentifier[p.ID] = p.Identifier
	}

	params := map[string]string{"parent": parentItem.ID}
	allItems, err := client.ListWorkItems(ctx, getProjectID(parentItem.Project), params)
	if err != nil {
		return toolError(fmt.Sprintf("failed to list children: %v", err)), nil
	}

	// Filter client-side: keep only items whose Parent UUID matches the resolved
	// parent. The Plane API accepts the parent query parameter as a hint but some
	// deployments return the full project list regardless; we enforce the filter
	// here so callers always get exactly the direct children of the given item.
	var children []plane.WorkItem
	for _, item := range allItems {
		if item.Parent != nil && *item.Parent == parentItem.ID {
			children = append(children, item)
		}
	}

	if len(children) == 0 {
		return toolText("[]"), nil
	}

	// Build YAML list of {identifier, name} for each child
	type childOut struct {
		Identifier string `yaml:"identifier"`
		Name       string `yaml:"name"`
	}

	out := make([]childOut, len(children))
	for i, c := range children {
		identifier := projectIDToIdentifier[getProjectID(c.Project)]
		if identifier == "" {
			identifier = getProjectID(c.Project)
		}
		out[i] = childOut{
			Identifier: fmt.Sprintf("%s-%d", identifier, c.SequenceID),
			Name:       c.Name,
		}
	}

	yamlBytes, err := yaml.Marshal(out)
	if err != nil {
		return toolError(fmt.Sprintf("failed to marshal children: %v", err)), nil
	}

	return toolText(string(yamlBytes)), nil
}

// moveWorkItem implements the move_work_item tool logic.
func moveWorkItem(ctx context.Context, args MoveWorkItemArgs, client planeClient, resolver planeResolver, formatter planeFormatter) (*mcp.CallToolResult, error) {
	// a. Parse the source identifier.
	srcProj, srcSeq, err := parseIdentifier(args.Identifier)
	if err != nil {
		return toolError(err.Error()), nil
	}

	// b. Resolve the target project ID.
	targetProj, err := resolver.ResolveProject(ctx, args.TargetProject)
	if err != nil {
		return toolError(fmt.Sprintf("failed to resolve target project %q: %v", args.TargetProject, err)), nil
	}
	targetProjectID := targetProj.ID

	// c. Fetch the original work item.
	srcItem, err := client.GetWorkItemByIdentifier(ctx, srcProj, srcSeq)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get source work item %s: %v", args.Identifier, err)), nil
	}
	srcProjectID := getProjectID(srcItem.Project)

	// d. Resolve labels from the source item in the target project by name.
	var labelIDs []string
	var warnings []string
	for _, l := range srcItem.Labels {
		var labelName string
		if l.Val != nil {
			labelName = l.Val.Name
		} else if l.ID != "" {
			labelName = l.ID // fallback: try ID as name
		}
		if labelName == "" {
			continue
		}
		label, err := resolver.ResolveLabel(ctx, targetProjectID, labelName)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("label %q not found in target project, skipping", labelName))
			continue
		}
		labelIDs = append(labelIDs, label.ID)
	}

	// e. Retrieve target project states and match the source state.
	targetStates, err := client.ListStates(ctx, targetProjectID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to list target project states: %v", err)), nil
	}
	srcStates, err := client.ListStates(ctx, srcProjectID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to list source project states: %v", err)), nil
	}

	// Determine the source state's name and group.
	var srcStateName, srcStateGroup string
	if srcItem.State.Val != nil {
		srcStateName = srcItem.State.Val.Name
		srcStateGroup = srcItem.State.Val.Group
	} else {
		// Look up by ID in source states.
		for _, s := range srcStates {
			if s.ID == srcItem.State.ID {
				srcStateName = s.Name
				srcStateGroup = s.Group
				break
			}
		}
	}

	// Match target state: exact name → group → default.
	var targetStateID string
	var targetStateName string

	// 1. Exact match by name (case-insensitive).
	for _, s := range targetStates {
		if strings.EqualFold(s.Name, srcStateName) {
			targetStateID = s.ID
			targetStateName = s.Name
			break
		}
	}

	// 2. Match by state group (case-insensitive).
	if targetStateID == "" && srcStateGroup != "" {
		for _, s := range targetStates {
			if strings.EqualFold(s.Group, srcStateGroup) {
				targetStateID = s.ID
				targetStateName = s.Name
				break
			}
		}
	}

	// 3. Fallback to default (first backlog/unstarted, or first available).
	if targetStateID == "" {
		for _, group := range []string{"backlog", "unstarted"} {
			for _, s := range targetStates {
				if strings.EqualFold(s.Group, group) {
					targetStateID = s.ID
					targetStateName = s.Name
					break
				}
			}
			if targetStateID != "" {
				break
			}
		}
	}
	if targetStateID == "" && len(targetStates) > 0 {
		targetStateID = targetStates[0].ID
		targetStateName = targetStates[0].Name
	}

	if targetStateID == "" {
		return toolError("target project has no states available"), nil
	}

	if targetStateName != srcStateName {
		warnings = append(warnings, fmt.Sprintf("target state %q differs from original state %q", targetStateName, srcStateName))
	}

	// f. Convert description HTML → Markdown → HTML for the target.
	var descHTML string
	if srcItem.DescriptionHTML != "" {
		md := plane.ConvertHTMLToMarkdown(srcItem.DescriptionHTML)
		descHTML = convertDescriptionToHTML(md)
	}

	// g. Create the target work item.
	body := map[string]any{
		"name":  srcItem.Name,
		"state": targetStateID,
	}
	if descHTML != "" {
		body["description_html"] = descHTML
	}
	if srcItem.Priority != "" {
		body["priority"] = srcItem.Priority
	}
	if len(labelIDs) > 0 {
		body["labels"] = labelIDs
	}
	if len(srcItem.Assignees) > 0 {
		body["assignees"] = extractAssigneeIDs(srcItem.Assignees)
	}
	if srcItem.Type != nil && *srcItem.Type != "" {
		body["type"] = *srcItem.Type
	}

	created, err := client.CreateWorkItem(ctx, targetProjectID, body)
	if err != nil {
		return toolError(fmt.Sprintf("failed to create target work item: %v", err)), nil
	}

	newIdentifier := fmt.Sprintf("%s-%d", targetProj.Identifier, created.SequenceID)

	// h. Handle the original work item.
	if args.DeleteOriginal {
		if err := client.DeleteWorkItem(ctx, srcProjectID, srcItem.ID); err != nil {
			warnings = append(warnings, fmt.Sprintf("failed to delete original work item: %v", err))
		}
	} else {
		// Rename original item.
		newName := fmt.Sprintf("MOVED TO %s - %s", newIdentifier, srcItem.Name)
		updateBody := map[string]any{
			"name": newName,
		}

		// Find cancelled state in source project.
		var cancelledStateID string
		for _, s := range srcStates {
			if strings.EqualFold(s.Group, "cancelled") {
				cancelledStateID = s.ID
				break
			}
		}
		if cancelledStateID != "" {
			updateBody["state"] = cancelledStateID
		} else {
			log.Printf("warning: no cancelled state found in source project, leaving state unchanged")
		}

		if _, err := client.UpdateWorkItem(ctx, srcProjectID, srcItem.ID, updateBody); err != nil {
			warnings = append(warnings, fmt.Sprintf("failed to update original work item: %v", err))
		}

		// Create a 'duplicate' relation on the original pointing to the new item.
		if err := client.CreateWorkItemRelation(ctx, srcProjectID, srcItem.ID, "duplicate", []string{created.ID}); err != nil {
			warnings = append(warnings, fmt.Sprintf("failed to create duplicate relation on original: %v", err))
		}
	}

	// Format the created work item for output.
	yamlOut, err := formatter.FormatWorkItemYAML(ctx, created, "full")
	if err != nil {
		return toolError(fmt.Sprintf("work item %s created but failed to format: %v", newIdentifier, err)), nil
	}

	resultText := fmt.Sprintf("Work item %s moved to %s in project %s.\n\n%s", args.Identifier, newIdentifier, targetProj.Name, yamlOut)
	if len(warnings) > 0 {
		resultText += "\nWarnings:\n"
		for _, w := range warnings {
			resultText += fmt.Sprintf("- %s\n", w)
		}
		resultText += "Please manually verify the original work item state and delete/link it if necessary.\n"
	}

	return toolText(resultText), nil
}

// createTask implements the create_task tool logic.
func createTask(ctx context.Context, args CreateTaskArgs, client planeClient, resolver planeResolver, formatter planeFormatter) (*mcp.CallToolResult, error) {
	proj, err := resolver.ResolveProject(ctx, args.Project)
	if err != nil {
		return toolError(fmt.Sprintf("failed to resolve project %q: %v", args.Project, err)), nil
	}
	projectID := proj.ID

	// Resolve the module up front (fail fast) — unlike assignees/labels, an unresolved
	// module is a hard error: it is the explicit intent of the field, and we must not
	// create an orphaned task that silently lands in no module.
	var module *plane.Module
	if args.Module != "" {
		module, err = resolver.ResolveModule(ctx, projectID, args.Module)
		if err != nil {
			return toolError(fmt.Sprintf("failed to resolve module %q: %v", args.Module, err)), nil
		}
	}

	// Resolve the parent work item (if any). The parent is identified by a
	// project-prefixed identifier like "EXEC-6". We parse it and fetch the
	// work item to obtain its UUID, which Plane's API expects in body["parent"].
	var parentItem *plane.WorkItem
	if args.Parent != "" {
		parentProjID, parentSeqID, err := parseIdentifier(args.Parent)
		if err != nil {
			return toolError(fmt.Sprintf("invalid parent identifier %q: %v", args.Parent, err)), nil
		}
		parentItem, err = client.GetWorkItemByIdentifier(ctx, parentProjID, parentSeqID)
		if err != nil {
			return toolError(fmt.Sprintf("failed to resolve parent work item %q: %v", args.Parent, err)), nil
		}
	}

	// Resolve assignees — skip failures with a warning.
	var assigneeIDs []string
	for _, a := range args.Assignees {
		member, err := resolver.ResolveMember(ctx, a)
		if err != nil {
			log.Printf("warning: failed to resolve assignee %q, skipping: %v", a, err)
			continue
		}
		assigneeIDs = append(assigneeIDs, member.ID)
	}

	// Resolve labels — skip failures with a warning.
	var labelIDs []string
	for _, l := range args.Labels {
		label, err := resolver.ResolveLabel(ctx, projectID, l)
		if err != nil {
			log.Printf("warning: failed to resolve label %q, skipping: %v", l, err)
			continue
		}
		labelIDs = append(labelIDs, label.ID)
	}

	body := map[string]any{
		"name": args.Name,
	}

	if args.Description != "" {
		body["description_html"] = convertDescriptionToHTML(args.Description)
	}
	if args.Priority != "" {
		body["priority"] = args.Priority
	}
	if len(assigneeIDs) > 0 {
		body["assignees"] = assigneeIDs
	}
	if len(labelIDs) > 0 {
		body["labels"] = labelIDs
	}
	if parentItem != nil {
		body["parent"] = parentItem.ID
	}

	created, err := client.CreateWorkItem(ctx, projectID, body)
	if err != nil {
		return toolError(fmt.Sprintf("failed to create work item: %v", err)), nil
	}

	// Associate with the resolved module (if any). The work item already exists at this
	// point, so on failure we surface a clear error noting the item was created — the
	// agent should fix the module association rather than retry the create.
	if module != nil {
		if err := client.AddWorkItemsToModule(ctx, projectID, module.ID, []string{created.ID}); err != nil {
			return toolError(fmt.Sprintf(
				"work item %q (id %s) was created but could not be added to module %q: %v",
				created.Name, created.ID, module.Name, err,
			)), nil
		}
	}

	yaml, err := formatter.FormatWorkItemYAML(ctx, created, "full")
	if err != nil {
		return toolError(fmt.Sprintf("failed to format created work item: %v", err)), nil
	}

	return toolText(yaml), nil
}

// listProjects implements the list_projects tool logic.
func listProjects(ctx context.Context, client planeClient) (*mcp.CallToolResult, error) {
	projects, err := client.ListProjects(ctx)
	if err != nil {
		return toolError(fmt.Sprintf("failed to list projects: %v", err)), nil
	}

	if len(projects) == 0 {
		return toolText("No projects found."), nil
	}

	var b strings.Builder
	for _, p := range projects {
		fmt.Fprintf(&b, "- identifier: %q\n  name: %q\n  id: %q\n", p.Identifier, p.Name, p.ID)
	}

	return toolText(b.String()), nil
}

// forbiddenProjectCharsRegex mirrors Plane's FORBIDDEN_IDENTIFIER_CHARS_PATTERN
// (`^.*[&+,:;$^}{*=?@#|'<>.()%!-].*$`): project names and identifiers may not
// contain any of these characters. Validating client-side gives callers a
// clean error instead of a raw 400 from the serializer.
var forbiddenProjectCharsRegex = regexp.MustCompile(`[&+,:;$^}{*=?@#|'<>.()%!-]`)

// validateProjectField checks a project name or identifier for presence,
// Plane's forbidden-character pattern, and Plane's max_length constraint
// (name: 255, identifier: 12 — db/models/project.py). Length is measured in
// runes to match Python's len() semantics.
func validateProjectField(field, value string, maxLen int) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s is required", field)
	}
	if forbiddenProjectCharsRegex.MatchString(value) {
		return fmt.Errorf("%s %q contains forbidden characters ( & + , : ; $ ^ } { * = ? @ # | ' < > . ( ) %% ! - )", field, value)
	}
	if n := utf8.RuneCountInString(value); n > maxLen {
		return fmt.Errorf("%s must be at most %d characters (got %d)", field, maxLen, n)
	}
	return nil
}

// memberLabel returns the best human-readable label for a member, applying
// the priority: DisplayName → FirstName+LastName → Email.
func memberLabel(m *plane.Member) string {
	if m == nil {
		return ""
	}
	if m.DisplayName != "" {
		return m.DisplayName
	}
	if full := strings.TrimSpace(m.FirstName + " " + m.LastName); full != "" {
		return full
	}
	return m.Email
}

// createProject implements the create_project tool logic.
func createProject(ctx context.Context, args CreateProjectArgs, client planeClient, resolver planeResolver) (*mcp.CallToolResult, error) {
	if err := validateProjectField("name", args.Name, 255); err != nil {
		return toolError(err.Error()), nil
	}
	if err := validateProjectField("identifier", args.Identifier, 12); err != nil {
		return toolError(err.Error()), nil
	}
	if args.Network != nil && *args.Network != 0 && *args.Network != 2 {
		return toolError(fmt.Sprintf("invalid network %d: must be 0 (secret) or 2 (public)", *args.Network)), nil
	}

	// Reject duplicates client-side for a clean error; Plane also enforces
	// per-workspace uniqueness of name and identifier. EqualFold is deliberate:
	// Plane validates uniqueness case-sensitively but uppercases identifiers on
	// save (db/models/project.py), so a case-variant identifier would otherwise
	// reach the database unique constraint and fail with a 500. For names the
	// check is stricter than Plane's (fail-safe direction).
	existing, err := client.ListProjects(ctx)
	if err != nil {
		return toolError(fmt.Sprintf("failed to list existing projects: %v", err)), nil
	}
	for _, p := range existing {
		if strings.EqualFold(p.Identifier, args.Identifier) {
			return toolError(fmt.Sprintf("a project with identifier %q already exists", args.Identifier)), nil
		}
		if strings.EqualFold(p.Name, args.Name) {
			return toolError(fmt.Sprintf("a project named %q already exists", args.Name)), nil
		}
	}

	params := plane.CreateProjectParams{
		Name:        strings.TrimSpace(args.Name),
		Identifier:  strings.TrimSpace(args.Identifier),
		Description: args.Description,
		Network:     args.Network,
		Emoji:       args.Emoji,
	}
	if strings.TrimSpace(args.ProjectLead) != "" {
		lead, err := resolver.ResolveMember(ctx, args.ProjectLead)
		if err != nil {
			return toolError(fmt.Sprintf("failed to resolve project lead %q: %v", args.ProjectLead, err)), nil
		}
		params.ProjectLead = lead.ID
	}

	created, err := client.CreateProject(ctx, params)
	if err != nil {
		return toolError(fmt.Sprintf("failed to create project: %v", err)), nil
	}

	// Read-after-write verification: the resolver re-fetches on cache miss, so
	// resolving the new identifier proves the project is visible to subsequent
	// tools rather than trusting the create response alone.
	verified, err := resolver.ResolveProject(ctx, created.Identifier)
	if err != nil {
		return toolError(fmt.Sprintf("project %q created (id %s) but failed post-create verification: %v", created.Name, created.ID, err)), nil
	}
	if verified.ID != created.ID {
		return toolError(fmt.Sprintf("project created (id %s) but verification resolved a different project (id %s)", created.ID, verified.ID)), nil
	}

	return toolText(fmt.Sprintf(
		"Project %q (identifier: %q, id: %q) created and verified. The caller is automatically a project admin and Plane created the default states; use provision_standard_labels to add the standard label taxonomy and add_project_members to grant access.",
		created.Name, created.Identifier, created.ID,
	)), nil
}

// listProjectMembers implements the list_project_members tool logic.
func listProjectMembers(ctx context.Context, args ListProjectMembersArgs, client planeClient, resolver planeResolver) (*mcp.CallToolResult, error) {
	proj, err := resolver.ResolveProject(ctx, args.Project)
	if err != nil {
		return toolError(fmt.Sprintf("failed to resolve project %q: %v", args.Project, err)), nil
	}

	members, err := client.ListProjectMembers(ctx, proj.ID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to list project members: %v", err)), nil
	}

	if len(members) == 0 {
		return toolText("No members found in this project."), nil
	}

	var b strings.Builder
	for _, m := range members {
		memberID := m.Member.ID
		label, email := "", ""
		if m.Member.Val != nil {
			memberID = m.Member.Val.ID
			label = memberLabel(m.Member.Val)
			email = m.Member.Val.Email
		} else if memberID != "" {
			// Bare UUID: fall back to the workspace member cache for display info.
			if resolved, rerr := resolver.ResolveMember(ctx, memberID); rerr == nil {
				label = memberLabel(resolved)
				email = resolved.Email
			}
		}
		if label == "" {
			label = memberID
		}
		fmt.Fprintf(&b, "- id: %q\n  member: %q\n  member_id: %q\n  email: %q\n  role: %s (%d)\n",
			m.ID, label, memberID, email, plane.RoleName(m.Role), m.Role)
	}

	return toolText(b.String()), nil
}

// addProjectMembers implements the add_project_members tool logic.
func addProjectMembers(ctx context.Context, args AddProjectMembersArgs, client planeClient, resolver planeResolver) (*mcp.CallToolResult, error) {
	if len(args.Members) == 0 {
		return toolError("at least one member is required"), nil
	}

	proj, err := resolver.ResolveProject(ctx, args.Project)
	if err != nil {
		return toolError(fmt.Sprintf("failed to resolve project %q: %v", args.Project, err)), nil
	}

	// Resolve all members and roles up front so a bad entry fails the whole
	// request before any write is attempted.
	type resolvedEntry struct {
		input plane.ProjectMemberInput
		label string
	}
	inputs := make([]plane.ProjectMemberInput, 0, len(args.Members))
	resolved := make([]resolvedEntry, 0, len(args.Members))
	for _, m := range args.Members {
		role, err := plane.ParseProjectRole(m.Role)
		if err != nil {
			return toolError(fmt.Sprintf("invalid role for member %q: %v", m.Member, err)), nil
		}
		member, err := resolver.ResolveMember(ctx, m.Member)
		if err != nil {
			return toolError(fmt.Sprintf("failed to resolve member %q: %v", m.Member, err)), nil
		}
		input := plane.ProjectMemberInput{MemberID: member.ID, Role: role}
		inputs = append(inputs, input)
		resolved = append(resolved, resolvedEntry{input: input, label: memberLabel(member)})
	}

	if err := client.AddProjectMembers(ctx, proj.ID, inputs); err != nil {
		return toolError(fmt.Sprintf("failed to add project members: %v (Plane enforces role mirroring: workspace admins can only join as project admins and workspace guests only as guests)", err)), nil
	}

	// Read-after-write verification: re-list memberships and confirm each
	// requested member is present with the requested role.
	memberships, err := client.ListProjectMembers(ctx, proj.ID)
	if err != nil {
		return toolError(fmt.Sprintf("members added but post-add verification failed: %v", err)), nil
	}
	byMemberID := make(map[string]plane.ProjectMember, len(memberships))
	for _, m := range memberships {
		id := m.Member.ID
		if m.Member.Val != nil {
			id = m.Member.Val.ID
		}
		byMemberID[id] = m
	}

	var applied, failed []string
	for _, r := range resolved {
		m, ok := byMemberID[r.input.MemberID]
		if !ok || m.Role != r.input.Role {
			failed = append(failed, fmt.Sprintf("%s (wanted %s)", r.label, plane.RoleName(r.input.Role)))
			continue
		}
		applied = append(applied, fmt.Sprintf("%s as %s", r.label, plane.RoleName(r.input.Role)))
	}
	if len(failed) > 0 {
		return toolError(fmt.Sprintf("some memberships did not verify: %s; applied: %s",
			strings.Join(failed, ", "), strings.Join(applied, ", "))), nil
	}

	return toolText(fmt.Sprintf("Added %d member(s) to project %q: %s.",
		len(applied), proj.Name, strings.Join(applied, ", "))), nil
}

// listProjectLabels implements the list_project_labels tool logic.
func listProjectLabels(ctx context.Context, args ListLabelsArgs, client planeClient, resolver planeResolver) (*mcp.CallToolResult, error) {
	proj, err := resolver.ResolveProject(ctx, args.Project)
	if err != nil {
		return toolError(fmt.Sprintf("failed to resolve project %q: %v", args.Project, err)), nil
	}

	labels, err := client.ListLabels(ctx, proj.ID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to list labels: %v", err)), nil
	}

	if len(labels) == 0 {
		return toolText("No labels found in this project."), nil
	}

	var b strings.Builder
	for _, lbl := range labels {
		fmt.Fprintf(&b, "- id: %q\n  name: %q\n  color: %q\n", lbl.ID, lbl.Name, lbl.Color)
	}

	return toolText(b.String()), nil
}

// listStates implements the list_states tool logic.
func listStates(ctx context.Context, args ListStatesArgs, client planeClient, resolver planeResolver) (*mcp.CallToolResult, error) {
	proj, err := resolver.ResolveProject(ctx, args.Project)
	if err != nil {
		return toolError(fmt.Sprintf("failed to resolve project %q: %v", args.Project, err)), nil
	}

	states, err := client.ListStates(ctx, proj.ID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to list states: %v", err)), nil
	}

	if len(states) == 0 {
		return toolText("No states found in this project."), nil
	}

	var b strings.Builder
	for _, s := range states {
		fmt.Fprintf(&b, "- id: %q\n  name: %q\n  group: %q\n", s.ID, s.Name, s.Group)
	}

	return toolText(b.String()), nil
}

// listModules implements the list_modules tool logic.
func listModules(ctx context.Context, args ListModulesArgs, client planeClient, resolver planeResolver) (*mcp.CallToolResult, error) {
	proj, err := resolver.ResolveProject(ctx, args.Project)
	if err != nil {
		return toolError(fmt.Sprintf("failed to resolve project %q: %v", args.Project, err)), nil
	}

	modules, err := client.ListModules(ctx, proj.ID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to list modules: %v", err)), nil
	}

	if len(modules) == 0 {
		return toolText("No modules found in this project."), nil
	}

	var b strings.Builder
	for _, m := range modules {
		fmt.Fprintf(&b, "- id: %q\n  name: %q\n", m.ID, m.Name)
	}

	return toolText(b.String()), nil
}

// setModule implements the set_module tool logic.
func setModule(ctx context.Context, args SetModuleArgs, client planeClient, resolver planeResolver) (*mcp.CallToolResult, error) {
	// Guard against empty module — it has no valid meaning for this tool.
	if strings.TrimSpace(args.Module) == "" {
		return toolError("module is required"), nil
	}

	// Parse the work item identifier to get project identifier and sequence ID.
	projIdentifier, seqID, err := parseIdentifier(args.WorkItem)
	if err != nil {
		return toolError(fmt.Sprintf("invalid work item identifier %q: %v", args.WorkItem, err)), nil
	}

	// Fetch the work item to get its UUID and project ID.
	item, err := client.GetWorkItemByIdentifier(ctx, projIdentifier, seqID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get work item %q: %v", args.WorkItem, err)), nil
	}

	projectID := getProjectID(item.Project)

	// Resolve the module (hard error if unresolved — mirrors create_task behaviour).
	module, err := resolver.ResolveModule(ctx, projectID, args.Module)
	if err != nil {
		return toolError(fmt.Sprintf("failed to resolve module %q: %v", args.Module, err)), nil
	}

	// Associate the work item with the module via the join endpoint.
	if err := client.AddWorkItemsToModule(ctx, projectID, module.ID, []string{item.ID}); err != nil {
		return toolError(fmt.Sprintf(
			"failed to add work item %q (id %s) to module %q: %v",
			item.Name, item.ID, module.Name, err,
		)), nil
	}

	return toolText(fmt.Sprintf("Work item %q (id %s) added to module %q (id %s).", item.Name, item.ID, module.Name, module.ID)), nil
}

// extractLabelIDs returns the ID strings from a slice of Expandable[Label],
// handling both expanded (Val != nil) and non-expanded (ID only) entries.
func extractLabelIDs(labels []plane.Expandable[plane.Label]) []string {
	ids := make([]string, 0, len(labels))
	for _, l := range labels {
		if l.Val != nil {
			ids = append(ids, l.Val.ID)
		} else if l.ID != "" {
			ids = append(ids, l.ID)
		}
	}
	return ids
}

// extractAssigneeIDs returns the ID strings from a slice of Expandable[Member],
// handling both expanded (Val != nil) and non-expanded (ID only) entries.
func extractAssigneeIDs(assignees []plane.Expandable[plane.Member]) []string {
	ids := make([]string, 0, len(assignees))
	for _, a := range assignees {
		if a.Val != nil {
			ids = append(ids, a.Val.ID)
		} else if a.ID != "" {
			ids = append(ids, a.ID)
		}
	}
	return ids
}

// addLabelToWorkItem implements the add_label_to_work_item tool logic.
//
// Non-atomicity note: because Plane has no atomic add/remove-label endpoint,
// this handler uses GET → mutate → PATCH-full-array. If two concurrent callers
// modify labels on the same work item, the later PATCH replaces the entire
// labels array and may silently overwrite the earlier change.
func addLabelToWorkItem(ctx context.Context, args AddLabelArgs, client planeClient, resolver planeResolver) (*mcp.CallToolResult, error) {
	projIdentifier, seqID, err := parseIdentifier(args.Identifier)
	if err != nil {
		return toolError(err.Error()), nil
	}

	item, err := client.GetWorkItemByIdentifier(ctx, projIdentifier, seqID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get work item %s: %v", args.Identifier, err)), nil
	}

	projectID := getProjectID(item.Project)

	label, err := resolver.ResolveLabel(ctx, projectID, args.Label)
	if err != nil {
		return toolError(fmt.Sprintf("failed to resolve label %q: %v", args.Label, err)), nil
	}

	currentIDs := extractLabelIDs(item.Labels)
	if slices.Contains(currentIDs, label.ID) {
		return toolText(fmt.Sprintf("Label %q is already attached to %s — no-op.", label.Name, args.Identifier)), nil
	}

	newIDs := append(currentIDs, label.ID)
	if _, err := client.UpdateWorkItem(ctx, projectID, item.ID, map[string]any{"labels": newIDs}); err != nil {
		return toolError(fmt.Sprintf("failed to attach label: %v", err)), nil
	}

	return toolText(fmt.Sprintf("Label %q attached to %s.", label.Name, args.Identifier)), nil
}

// removeLabelFromWorkItem implements the remove_label_from_work_item tool logic.
func removeLabelFromWorkItem(ctx context.Context, args RemoveLabelArgs, client planeClient, resolver planeResolver) (*mcp.CallToolResult, error) {
	projIdentifier, seqID, err := parseIdentifier(args.Identifier)
	if err != nil {
		return toolError(err.Error()), nil
	}

	item, err := client.GetWorkItemByIdentifier(ctx, projIdentifier, seqID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get work item %s: %v", args.Identifier, err)), nil
	}

	projectID := getProjectID(item.Project)

	label, err := resolver.ResolveLabel(ctx, projectID, args.Label)
	if err != nil {
		return toolError(fmt.Sprintf("failed to resolve label %q: %v", args.Label, err)), nil
	}

	currentIDs := extractLabelIDs(item.Labels)
	if !slices.Contains(currentIDs, label.ID) {
		return toolText(fmt.Sprintf("Label %q is not attached to %s — no-op.", label.Name, args.Identifier)), nil
	}

	// Build a new slice excluding the target label.
	newIDs := make([]string, 0, len(currentIDs))
	for _, id := range currentIDs {
		if id != label.ID {
			newIDs = append(newIDs, id)
		}
	}
	if _, err := client.UpdateWorkItem(ctx, projectID, item.ID, map[string]any{"labels": newIDs}); err != nil {
		return toolError(fmt.Sprintf("failed to detach label: %v", err)), nil
	}

	return toolText(fmt.Sprintf("Label %q removed from %s.", label.Name, args.Identifier)), nil
}

// createProjectLabel implements the create_project_label tool logic.
func createProjectLabel(ctx context.Context, args CreateProjectLabelArgs, client planeClient, resolver planeResolver) (*mcp.CallToolResult, error) {
	if strings.TrimSpace(args.Name) == "" {
		return toolError("name is required"), nil
	}

	proj, err := resolver.ResolveProject(ctx, args.Project)
	if err != nil {
		return toolError(fmt.Sprintf("failed to resolve project %q: %v", args.Project, err)), nil
	}

	// Check for duplicate name.
	labels, err := client.ListLabels(ctx, proj.ID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to list labels: %v", err)), nil
	}
	for _, l := range labels {
		if strings.EqualFold(l.Name, args.Name) {
			return toolError(fmt.Sprintf("a label named %q already exists in project %q", args.Name, proj.Name)), nil
		}
	}

	label, err := client.CreateLabel(ctx, proj.ID, args.Name, args.Color)
	if err != nil {
		return toolError(fmt.Sprintf("failed to create label: %v", err)), nil
	}

	return toolText(fmt.Sprintf("Label %q (id: %q, color: %q) created in project %q.", label.Name, label.ID, label.Color, proj.Name)), nil
}

// updateProjectLabel implements the update_project_label tool logic.
func updateProjectLabel(ctx context.Context, args UpdateProjectLabelArgs, client planeClient, resolver planeResolver) (*mcp.CallToolResult, error) {
	proj, err := resolver.ResolveProject(ctx, args.Project)
	if err != nil {
		return toolError(fmt.Sprintf("failed to resolve project %q: %v", args.Project, err)), nil
	}

	label, err := resolver.ResolveLabel(ctx, proj.ID, args.Label)
	if err != nil {
		return toolError(fmt.Sprintf("failed to resolve label %q in project %q: %v", args.Label, proj.Name, err)), nil
	}

	name := ""
	if args.Name != nil {
		name = *args.Name
	}
	color := ""
	if args.Color != nil {
		color = *args.Color
	}
	if name == "" && color == "" {
		return toolError("at least one of name or color is required"), nil
	}

	updated, err := client.UpdateLabel(ctx, proj.ID, label.ID, name, color)
	if err != nil {
		return toolError(fmt.Sprintf("failed to update label: %v", err)), nil
	}

	return toolText(fmt.Sprintf("Label %q updated (name: %q, color: %q).", updated.Name, updated.Name, updated.Color)), nil
}

// deleteProjectLabel implements the delete_project_label tool logic.
func deleteProjectLabel(ctx context.Context, args DeleteProjectLabelArgs, client planeClient, resolver planeResolver) (*mcp.CallToolResult, error) {
	if !args.Confirm {
		return toolError("confirm=true is required to delete a label"), nil
	}

	proj, err := resolver.ResolveProject(ctx, args.Project)
	if err != nil {
		return toolError(fmt.Sprintf("failed to resolve project %q: %v", args.Project, err)), nil
	}

	label, err := resolver.ResolveLabel(ctx, proj.ID, args.Label)
	if err != nil {
		return toolError(fmt.Sprintf("failed to resolve label %q in project %q: %v", args.Label, proj.Name, err)), nil
	}

	if err := client.DeleteLabel(ctx, proj.ID, label.ID); err != nil {
		return toolError(fmt.Sprintf("failed to delete label: %v", err)), nil
	}

	return toolText(fmt.Sprintf("Label %q deleted from project %q.", label.Name, proj.Name)), nil
}

// standardLabelDefs returns the canonical standard label taxonomy as a map of
// label group names to label definitions.
type standardLabelDef struct {
	Name  string
	Color string
}

func standardLabelDefs() map[string][]standardLabelDef {
	return map[string][]standardLabelDef{
		"role": {
			{Name: "role:planner", Color: "#06b6d4"},
			{Name: "role:orchestrator", Color: "#8b5cf6"},
			{Name: "role:executor", Color: "#10b981"},
			{Name: "role:reviewer", Color: "#e11d48"},
			{Name: "role:researcher", Color: "#f472b6"},
		},
		"type": {
			{Name: "type:bug", Color: "#ef4444"},
			{Name: "type:feature", Color: "#3b82f6"},
			{Name: "type:chore", Color: "#9ca3af"},
			{Name: "type:infra", Color: "#f97316"},
			{Name: "type:research", Color: "#a855f7"},
			{Name: "type:propagation", Color: "#f59e0b"},
		},
		"source": {
			{Name: "source:human", Color: "#f59e0b"},
			{Name: "source:agent", Color: "#6366f1"},
		},
		"review": {
			{Name: "review:standard", Color: "#0693e3"},
			{Name: "review:adversarial", Color: "#ff6900"},
		},
		"review-tier": {
			{Name: "review-tier:fast", Color: "#22c55e"},
			{Name: "review-tier:pro", Color: "#eab308"},
			{Name: "review-tier:deep", Color: "#dc2626"},
		},
	}
}

// provisionStandardLabels implements the provision_standard_labels tool logic.
func provisionStandardLabels(ctx context.Context, args ProvisionStandardLabelsArgs, client planeClient, resolver planeResolver) (*mcp.CallToolResult, error) {
	var projects []plane.Project

	if strings.EqualFold(args.Project, "all") {
		var err error
		projects, err = client.ListProjects(ctx)
		if err != nil {
			return toolError(fmt.Sprintf("failed to list projects: %v", err)), nil
		}
	} else {
		proj, err := resolver.ResolveProject(ctx, args.Project)
		if err != nil {
			return toolError(fmt.Sprintf("failed to resolve project %q: %v", args.Project, err)), nil
		}
		projects = []plane.Project{*proj}
	}

	defs := standardLabelDefs()
	var b strings.Builder

	// Collect all groups in display order.
	groups := []struct {
		Group string
		Defs  []standardLabelDef
	}{
		{"role", defs["role"]},
		{"type", defs["type"]},
		{"source", defs["source"]},
		{"review", defs["review"]},
		{"review-tier", defs["review-tier"]},
	}

	for _, proj := range projects {
		existing, err := client.ListLabels(ctx, proj.ID)
		if err != nil {
			log.Printf("warning: failed to list labels for project %q (%s): %v", proj.Name, proj.ID, err)
			continue
		}

		existingByName := make(map[string]bool, len(existing))
		for _, l := range existing {
			existingByName[strings.ToLower(l.Name)] = true
		}

		var created []string
		var skipped []string

		for _, grp := range groups {
			for _, def := range grp.Defs {
				if existingByName[strings.ToLower(def.Name)] {
					skipped = append(skipped, def.Name)
					continue
				}
				if args.DryRun {
					created = append(created, def.Name+" (dry-run)")
				} else {
					label, err := client.CreateLabel(ctx, proj.ID, def.Name, def.Color)
					if err != nil {
						log.Printf("warning: failed to create label %q in project %q: %v", def.Name, proj.Name, err)
						continue
					}
					created = append(created, label.Name)
				}
			}
		}

		fmt.Fprintf(&b, "Project: %q (%s)\n", proj.Name, proj.Identifier)
		if args.DryRun {
			fmt.Fprintf(&b, "  [dry-run] Would create %d label(s)\n", len(created))
		} else {
			fmt.Fprintf(&b, "  Created %d label(s)\n", len(created))
		}
		if len(skipped) > 0 {
			fmt.Fprintf(&b, "  Skipped %d existing label(s)\n", len(skipped))
		}
		b.WriteString("\n")
	}

	return toolText(strings.TrimSpace(b.String())), nil
}

// assignWorkItem implements the assign_work_item tool logic.
//
// Modes:
//   - "set" (default): replaces the entire assignees list with the resolved IDs.
//   - "add": appends resolved IDs to the current assignees list (idempotent — no duplicates).
//   - "remove": removes resolved IDs from the current assignees list.
//
// An empty assignees list with mode "set" clears all assignees.
//
// Non-atomicity note: because Plane has no atomic add/remove-assignee endpoint,
// this handler uses GET → mutate → PATCH-full-array. Concurrent callers may race.
func assignWorkItem(ctx context.Context, args AssignWorkItemArgs, client planeClient, resolver planeResolver) (*mcp.CallToolResult, error) {
	mode := args.Mode
	if mode == "" {
		mode = "set"
	}
	if mode != "set" && mode != "add" && mode != "remove" {
		return toolError(fmt.Sprintf("invalid mode %q: must be 'set', 'add', or 'remove'", mode)), nil
	}

	projIdentifier, seqID, err := parseIdentifier(args.Identifier)
	if err != nil {
		return toolError(err.Error()), nil
	}

	item, err := client.GetWorkItemByIdentifier(ctx, projIdentifier, seqID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get work item %s: %v", args.Identifier, err)), nil
	}

	projectID := getProjectID(item.Project)

	// Resolve all new assignees up front.
	var resolved []plane.Member
	for _, a := range args.Assignees {
		member, err := resolver.ResolveMember(ctx, a)
		if err != nil {
			return toolError(fmt.Sprintf("failed to resolve assignee %q: %v", a, err)), nil
		}
		resolved = append(resolved, *member)
	}

	currentIDs := extractAssigneeIDs(item.Assignees)

	newIDs := make([]string, 0, len(currentIDs)+len(resolved))
	switch mode {
	case "set":
		for _, m := range resolved {
			newIDs = append(newIDs, m.ID)
		}
	case "add":
		// Start from current, append only new IDs.
		newIDs = append(newIDs, currentIDs...)
		for _, m := range resolved {
			if !slices.Contains(newIDs, m.ID) {
				newIDs = append(newIDs, m.ID)
			}
		}
	case "remove":
		// Build a set of IDs to remove.
		removeSet := make(map[string]struct{}, len(resolved))
		for _, m := range resolved {
			removeSet[m.ID] = struct{}{}
		}
		for _, id := range currentIDs {
			if _, ok := removeSet[id]; !ok {
				newIDs = append(newIDs, id)
			}
		}
	}

	if _, err := client.UpdateWorkItem(ctx, projectID, item.ID, map[string]any{"assignees": newIDs}); err != nil {
		return toolError(fmt.Sprintf("failed to update assignees: %v", err)), nil
	}

	if len(newIDs) == 0 {
		return toolText(fmt.Sprintf("Assignees cleared on %s.", args.Identifier)), nil
	}

	var names []string
	for _, m := range resolved {
		names = append(names, m.DisplayName)
	}
	switch mode {
	case "add":
		return toolText(fmt.Sprintf("Assignees %v added to %s.", names, args.Identifier)), nil
	case "remove":
		return toolText(fmt.Sprintf("Assignees %v removed from %s.", names, args.Identifier)), nil
	default:
		return toolText(fmt.Sprintf("Assignees %v set on %s.", names, args.Identifier)), nil
	}
}

// listWorkItems implements the list_work_items tool logic.
func listWorkItems(ctx context.Context, args ListWorkItemsArgs, client planeClient, resolver planeResolver, formatter planeFormatter) (*mcp.CallToolResult, error) {
	proj, err := resolver.ResolveProject(ctx, args.Project)
	if err != nil {
		return toolError(fmt.Sprintf("failed to resolve project %q: %v", args.Project, err)), nil
	}

	// Determine whether we need client-side state_group filtering.
	filterByStateGroup := args.StateGroup != nil && *args.StateGroup != ""

	params := map[string]string{}
	if args.Priority != nil && *args.Priority != "" {
		params["priority"] = *args.Priority
	}
	if args.Type != nil && *args.Type != "" {
		params["type"] = *args.Type
	}

	// Resolve state name to UUID.
	if args.State != nil && *args.State != "" {
		state, err := resolver.ResolveState(ctx, proj.ID, *args.State)
		if err != nil {
			return toolError(fmt.Sprintf("failed to resolve state %q: %v", *args.State, err)), nil
		}
		params["state"] = state.ID
	}

	// Resolve module name to UUID.
	if args.Module != nil && *args.Module != "" {
		module, err := resolver.ResolveModule(ctx, proj.ID, *args.Module)
		if err != nil {
			return toolError(fmt.Sprintf("failed to resolve module %q: %v", *args.Module, err)), nil
		}
		params["module"] = module.ID
	}

	// Resolve assignee names to UUIDs.
	if len(args.Assignees) > 0 {
		var ids []string
		for _, a := range args.Assignees {
			member, err := resolver.ResolveMember(ctx, a)
			if err != nil {
				return toolError(fmt.Sprintf("failed to resolve assignee %q: %v", a, err)), nil
			}
			ids = append(ids, member.ID)
		}
		params["assignees"] = strings.Join(ids, ",")
	}

	// Resolve label names to UUIDs.
	if len(args.Labels) > 0 {
		var ids []string
		for _, l := range args.Labels {
			label, err := resolver.ResolveLabel(ctx, proj.ID, l)
			if err != nil {
				return toolError(fmt.Sprintf("failed to resolve label %q: %v", l, err)), nil
			}
			ids = append(ids, label.ID)
		}
		params["labels"] = strings.Join(ids, ",")
	}

	// When filtering by state_group, do NOT forward state_group to the
	// API (the Plane API ignores it). We strip the user's limit parameter
	// to get all results for client-side filtering, but set a safety cap
	// of 1000 to prevent runaway requests.
	maxItems := 1000
	if filterByStateGroup {
		params["limit"] = strconv.Itoa(maxItems)
		// If args.Limit is set, it is applied AFTER client-side filtering (see below).
	} else {
		if args.Limit != nil && *args.Limit > 0 {
			params["limit"] = strconv.Itoa(*args.Limit)
		}
	}

	items, err := client.ListWorkItems(ctx, proj.ID, params)
	if err != nil {
		return toolError(fmt.Sprintf("failed to list work items: %v", err)), nil
	}

	// Client-side state_group filtering.
	if filterByStateGroup {
		states, err := client.ListStates(ctx, proj.ID)
		if err != nil {
			return toolError(fmt.Sprintf("failed to list states for state_group filtering: %v", err)), nil
		}

		stateGroupByID := make(map[string]string, len(states))
		for _, s := range states {
			stateGroupByID[s.ID] = s.Group
		}

		var filtered []plane.WorkItem
		for _, item := range items {
			stateID := item.State.ID
			if item.State.Val != nil {
				stateID = item.State.Val.ID
			}
			group, ok := stateGroupByID[stateID]
			if ok && strings.EqualFold(group, *args.StateGroup) {
				filtered = append(filtered, item)
			}
		}

		// Apply limit after filtering.
		if args.Limit != nil && *args.Limit > 0 && len(filtered) > *args.Limit {
			filtered = filtered[:*args.Limit]
		}

		items = filtered
	}

	if len(items) == 0 {
		return toolText("[]"), nil
	}

	yaml, err := formatter.FormatWorkItemsYAML(ctx, items, "summary_with_labels")
	if err != nil {
		return toolError(fmt.Sprintf("failed to format work items: %v", err)), nil
	}

	return toolText(yaml), nil
}

// searchWorkItems implements the search_work_items tool logic.
func searchWorkItems(ctx context.Context, args SearchWorkItemsArgs, client planeClient, resolver planeResolver, formatter planeFormatter) (*mcp.CallToolResult, error) {
	if args.Query == "" {
		return toolError("query is required"), nil
	}

	params := map[string]string{
		"search": args.Query,
	}

	if args.Project != nil && *args.Project != "" {
		proj, err := resolver.ResolveProject(ctx, *args.Project)
		if err != nil {
			return toolError(fmt.Sprintf("failed to resolve project %q: %v", *args.Project, err)), nil
		}
		params["project_id"] = proj.ID
	}

	// Default limit to 10; hard cap at 20.
	limit := 10
	if args.Limit != nil {
		if *args.Limit <= 0 {
			limit = 10
		} else if *args.Limit > 20 {
			limit = 20
		} else {
			limit = *args.Limit
		}
	}
	params["limit"] = strconv.Itoa(limit)

	results, err := client.SearchWorkItems(ctx, params)
	if err != nil {
		return toolError(fmt.Sprintf("failed to search work items: %v", err)), nil
	}

	if len(results) == 0 {
		return toolText("[]"), nil
	}

	var items []plane.WorkItem
	for _, r := range results {
		item, err := client.GetWorkItemByIdentifier(ctx, r.ProjectIdentifier, r.SequenceID)
		if err != nil {
			log.Printf("search_work_items: skipping %s-%d: %v", r.ProjectIdentifier, r.SequenceID, err)
			continue
		}
		items = append(items, *item)
	}

	if len(items) == 0 {
		return toolText("[]"), nil
	}

	yaml, err := formatter.FormatWorkItemsYAML(ctx, items, "summary")
	if err != nil {
		return toolError(fmt.Sprintf("failed to format work items: %v", err)), nil
	}

	return toolText(yaml), nil
}

// updateWorkItem implements the update_work_item tool logic.
// All optional fields use pointers: nil means "omit from PATCH", non-nil means "set to this value".
func updateWorkItem(ctx context.Context, args UpdateWorkItemArgs, client planeClient, resolver planeResolver, formatter planeFormatter) (*mcp.CallToolResult, error) {
	projIdentifier, seqID, err := parseIdentifier(args.Identifier)
	if err != nil {
		return toolError(err.Error()), nil
	}

	item, err := client.GetWorkItemByIdentifier(ctx, projIdentifier, seqID)
	if err != nil {
		return toolError(fmt.Sprintf("failed to get work item %s: %v", args.Identifier, err)), nil
	}

	projectID := getProjectID(item.Project)

	// Normalize empty/whitespace module to nil so it's treated as "not provided",
	// matching the semantics create_task uses (args.Module != "").
	if args.Module != nil && strings.TrimSpace(*args.Module) == "" {
		args.Module = nil
	}

	body := map[string]any{}

	if args.Name != nil {
		body["name"] = *args.Name
	}
	if args.Description != nil {
		body["description_html"] = convertDescriptionToHTML(*args.Description)
	}
	if args.Priority != nil {
		body["priority"] = *args.Priority
	}
	if args.State != nil {
		state, err := resolver.ResolveState(ctx, projectID, *args.State)
		if err != nil {
			return toolError(fmt.Sprintf("failed to resolve state %q: %v", *args.State, err)), nil
		}
		body["state"] = state.ID
	}

	// Only require at least one PATCH field if no module is specified — a
	// module-only update is valid (module association uses a separate join endpoint).
	if len(body) == 0 && args.Module == nil {
		return toolError("at least one of name, description, priority, state, or module is required"), nil
	}

	if len(body) > 0 {
		updated, err := client.UpdateWorkItem(ctx, projectID, item.ID, body)
		if err != nil {
			return toolError(fmt.Sprintf("failed to update work item: %v", err)), nil
		}
		item = updated
	}

	// Handle module association (join endpoint, not a PATCH field).
	if args.Module != nil {
		module, err := resolver.ResolveModule(ctx, projectID, *args.Module)
		if err != nil {
			return toolError(fmt.Sprintf("failed to resolve module %q: %v", *args.Module, err)), nil
		}
		if err := client.AddWorkItemsToModule(ctx, projectID, module.ID, []string{item.ID}); err != nil {
			return toolError(fmt.Sprintf(
				"work item %q (id %s) was updated but could not be added to module %q: %v",
				item.Name, item.ID, module.Name, err,
			)), nil
		}
	}

	yaml, err := formatter.FormatWorkItemYAML(ctx, item, "full")
	if err != nil {
		return toolError(fmt.Sprintf("failed to format updated work item: %v", err)), nil
	}

	return toolText(yaml), nil
}

// createTaskInputSchema builds the JSON Schema for the create_task tool.
// It overrides the FlexibleStringSlice type to accept "string" in addition
// to "null" and "array", so that MCP clients which serialise array
// arguments as JSON strings (e.g. "[\"uuid\"]") pass schema validation.
func createTaskInputSchema() *jsonschema.Schema {
	schema, err := jsonschema.For[CreateTaskArgs](&jsonschema.ForOptions{
		TypeSchemas: map[reflect.Type]*jsonschema.Schema{
			reflect.TypeFor[FlexibleStringSlice](): {
				Types: []string{"null", "array", "string"},
				Items: &jsonschema.Schema{Type: "string"},
			},
		},
	})
	if err != nil {
		// Should never happen for a well-known struct.
		panic(fmt.Sprintf("create_task: failed to build input schema: %v", err))
	}
	return schema
}

// assignWorkItemInputSchema builds the JSON Schema for the assign_work_item tool.
// It overrides the FlexibleStringSlice type to accept "string" in addition
// to "null" and "array", so that MCP clients which serialise array
// arguments as JSON strings (e.g. "[\"uuid\"]") pass schema validation.
// It also constrains mode to the three valid values.
func assignWorkItemInputSchema() *jsonschema.Schema {
	schema, err := jsonschema.For[AssignWorkItemArgs](&jsonschema.ForOptions{
		TypeSchemas: map[reflect.Type]*jsonschema.Schema{
			reflect.TypeFor[FlexibleStringSlice](): {
				Types: []string{"null", "array", "string"},
				Items: &jsonschema.Schema{Type: "string"},
			},
		},
	})
	if err != nil {
		panic(fmt.Sprintf("assign_work_item: failed to build input schema: %v", err))
	}
	// Constrain mode to the three valid values.
	for name, prop := range schema.Properties {
		if name == "mode" {
			prop.Enum = []any{"set", "add", "remove"}
		}
	}
	return schema
}

// listWorkItemsInputSchema builds the JSON Schema for the list_work_items tool.
// It overrides the FlexibleStringSlice type to accept "string" in addition
// to "null" and "array", so that MCP clients which serialise array
// arguments as JSON strings (e.g. "[\"uuid\"]") pass schema validation.
func listWorkItemsInputSchema() *jsonschema.Schema {
	schema, err := jsonschema.For[ListWorkItemsArgs](&jsonschema.ForOptions{
		TypeSchemas: map[reflect.Type]*jsonschema.Schema{
			reflect.TypeFor[FlexibleStringSlice](): {
				Types: []string{"null", "array", "string"},
				Items: &jsonschema.Schema{Type: "string"},
			},
		},
	})
	if err != nil {
		panic(fmt.Sprintf("list_work_items: failed to build input schema: %v", err))
	}
	return schema
}

// getWorkItemInputSchema builds the JSON Schema for the get_work_item tool.
// It constrains detail to the three canonical string enum values and adds
// per-value descriptions so that LLM callers know when to use each level.
func getWorkItemInputSchema() *jsonschema.Schema {
	schema, err := jsonschema.For[GetWorkItemArgs](nil)
	if err != nil {
		panic(fmt.Sprintf("get_work_item: failed to build input schema: %v", err))
	}
	// Constrain detail to the canonical enum values, document each level, and
	// give it a default so omitting it is valid (defaults to "summary").
	for name, prop := range schema.Properties {
		if name == "detail" {
			prop.Enum = []any{DetailSummary, DetailFull, DetailSummaryWithLabels}
			prop.Default = json.RawMessage(`"` + DetailSummary + `"`)
			prop.Description = `Level of detail to return. Optional; defaults to "summary". One of:
  "summary"             — identifier, name, state, priority, and assignees only (default; use for listings and quick lookups)
  "full"                — all fields including description, labels, relations, dates, and metadata (use when the full context is needed)
  "summary_with_labels" — summary fields plus labels (use when label context matters but full detail is not required)`
		}
	}
	// detail is optional (it has a default), so drop it from the inferred
	// required set. Without this, the SDK rejects ordinary identifier-only calls
	// with "missing properties: [detail]" before the handler's default applies.
	required := schema.Required[:0]
	for _, name := range schema.Required {
		if name != "detail" {
			required = append(required, name)
		}
	}
	schema.Required = required
	return schema
}

func listIntakeWorkItemsInputSchema() *jsonschema.Schema {
	schema, err := jsonschema.For[ListIntakeWorkItemsArgs](nil)
	if err != nil {
		panic(fmt.Sprintf("list_intake_work_items: failed to build input schema: %v", err))
	}
	if status, ok := schema.Properties["status"]; ok {
		status.Enum = []any{"pending", "declined", "snoozed", "accepted", "duplicate", "-2", "-1", "0", "1", "2"}
		status.Description = "Optional client-side filter. Plane status names are pending, declined, snoozed, accepted, and duplicate."
	}
	return schema
}

func getIntakeWorkItemInputSchema() *jsonschema.Schema {
	schema, err := jsonschema.For[GetIntakeWorkItemArgs](nil)
	if err != nil {
		panic(fmt.Sprintf("get_intake_work_item: failed to build input schema: %v", err))
	}
	return schema
}

func acceptIntakeWorkItemInputSchema() *jsonschema.Schema {
	schema, err := jsonschema.For[AcceptIntakeWorkItemArgs](nil)
	if err != nil {
		panic(fmt.Sprintf("accept_intake_work_item: failed to build input schema: %v", err))
	}
	return schema
}

func declineIntakeWorkItemInputSchema() *jsonschema.Schema {
	schema, err := jsonschema.For[DeclineIntakeWorkItemArgs](nil)
	if err != nil {
		panic(fmt.Sprintf("decline_intake_work_item: failed to build input schema: %v", err))
	}
	if reason, ok := schema.Properties["reason"]; ok {
		reason.Description = "Optional reason recorded as a comment on the underlying work item; the Intake endpoint has no reason field."
	}
	return schema
}

func snoozeIntakeWorkItemInputSchema() *jsonschema.Schema {
	schema, err := jsonschema.For[SnoozeIntakeWorkItemArgs](nil)
	if err != nil {
		panic(fmt.Sprintf("snooze_intake_work_item: failed to build input schema: %v", err))
	}
	if till, ok := schema.Properties["snoozed_till"]; ok {
		till.Description = "RFC3339 deadline (e.g. 2026-08-29T20:42:39Z). Past timestamps are rejected because Plane hides expired snoozed records from the API entirely."
	}
	return schema
}

func markIntakeDuplicateInputSchema() *jsonschema.Schema {
	schema, err := jsonschema.For[MarkIntakeDuplicateArgs](nil)
	if err != nil {
		panic(fmt.Sprintf("mark_intake_duplicate: failed to build input schema: %v", err))
	}
	if dup, ok := schema.Properties["duplicate_to"]; ok {
		dup.Description = "Project-prefixed identifier of the existing canonical work item (e.g. ASBX-12). The target is never modified."
	}
	return schema
}

func createIntakeWorkItemInputSchema() *jsonschema.Schema {
	schema, err := jsonschema.For[CreateIntakeWorkItemArgs](nil)
	if err != nil {
		panic(fmt.Sprintf("create_intake_work_item: failed to build input schema: %v", err))
	}
	if name, ok := schema.Properties["name"]; ok {
		name.Description = "Short idea title."
	}
	if desc, ok := schema.Properties["description"]; ok {
		desc.Description = "Optional Markdown description converted to Plane rich text."
	}
	if priority, ok := schema.Properties["priority"]; ok {
		priority.Enum = []any{"urgent", "high", "medium", "low", "none"}
		priority.Default = json.RawMessage(`"none"`)
		priority.Description = "Optional priority; defaults to none."
	}
	required := schema.Required[:0]
	for _, req := range schema.Required {
		if req != "priority" {
			required = append(required, req)
		}
	}
	schema.Required = required
	return schema
}

func updateIntakeWorkItemInputSchema() *jsonschema.Schema {
	schema, err := jsonschema.For[UpdateIntakeWorkItemArgs](nil)
	if err != nil {
		panic(fmt.Sprintf("update_intake_work_item: failed to build input schema: %v", err))
	}
	if id, ok := schema.Properties["identifier"]; ok {
		id.Description = "Project-prefixed identifier of a pending Intake item (e.g. ASBX-10)."
	}
	if name, ok := schema.Properties["name"]; ok {
		name.Description = "Replacement short title."
	}
	if priority, ok := schema.Properties["priority"]; ok {
		priority.Enum = []any{"urgent", "high", "medium", "low", "none"}
		priority.Description = "Replacement priority."
	}
	return schema
}

// ---------------------------------------------------------------------------
// Register — wires up all tools to the MCP server
// ---------------------------------------------------------------------------

// registerWithDeps is the testable core of Register that accepts interface types.
// Production code calls this via Register() in register.go.
//
// The following slices define which profile(s) each tool is gated to.
// They are package-level so tests can reference the same values and
// cannot drift from the implementation.
var workerPlannerFull = []string{"worker", "planner", "full"}
var plannerFull = []string{"planner", "full"}
var workerPlannerFullReviewer = []string{"worker", "planner", "full", "reviewer"}
var plannerFullReviewer = []string{"planner", "full", "reviewer"}
var fullOnly = []string{"full"}

func registerWithDeps(server *mcp.Server, client planeClient, resolver planeResolver, formatter planeFormatter, cfg *config.Config) {
	falsePtr := false
	truePtr := true
	falseOW := false

	if shouldRegister("find_my_work", workerPlannerFullReviewer, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "find_my_work",
			Description: "List all work items assigned to the current user, optionally filtered by project and state group.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args FindMyWorkArgs) (*mcp.CallToolResult, any, error) {
			result, err := findMyWork(ctx, args, client, resolver, formatter)
			return result, nil, err
		})
	}

	if shouldRegister("list_projects", workerPlannerFullReviewer, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "list_projects",
			Description: "List all projects, returning each project's identifier, name, and id.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args ListProjectsArgs) (*mcp.CallToolResult, any, error) {
			result, err := listProjects(ctx, client)
			return result, nil, err
		})
	}

	if shouldRegister("create_project", fullOnly, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "create_project",
			Description: "Create a new project in the workspace. Requires the API key owner to hold workspace admin or member role. Requires name (max 255 chars) and identifier (shorthand, max 12 chars, e.g. 'PB'); both must be unique per workspace and cannot contain special characters (& + , : ; $ ^ } { * = ? @ # | ' < > . ( ) % ! -). Optional description, network (0=secret, 2=public), emoji, and project_lead (resolved by name, email, or ID). The caller automatically becomes project admin and Plane creates the default states. Verified by re-resolving the project after creation.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &falsePtr, IdempotentHint: false, OpenWorldHint: &falseOW},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args CreateProjectArgs) (*mcp.CallToolResult, any, error) {
			result, err := createProject(ctx, args, client, resolver)
			return result, nil, err
		})
	}

	if shouldRegister("list_project_members", fullOnly, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "list_project_members",
			Description: "List all members of a project with their membership id, member id, email, and project role (admin/member/guest).",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &falseOW},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args ListProjectMembersArgs) (*mcp.CallToolResult, any, error) {
			result, err := listProjectMembers(ctx, args, client, resolver)
			return result, nil, err
		})
	}

	if shouldRegister("add_project_members", fullOnly, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "add_project_members",
			Description: "Add workspace members to a project or change their project role (upsert: existing memberships are updated, deactivated ones reactivated). Members are resolved by name, display name, email, or ID; roles are admin|member|guest (or 20|15|5). Plane enforces role mirroring: workspace admins can only join as project admins and workspace guests only as guests. Requires project admin. Notifies added members by email via Plane — re-running re-sends those emails, so retries are not side-effect free. Verified by re-listing memberships after the write.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &falsePtr, IdempotentHint: false, OpenWorldHint: &falseOW},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args AddProjectMembersArgs) (*mcp.CallToolResult, any, error) {
			result, err := addProjectMembers(ctx, args, client, resolver)
			return result, nil, err
		})
	}

	if shouldRegister("list_project_labels", workerPlannerFullReviewer, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "list_project_labels",
			Description: "List all labels in a project, returning each label's id, name, and color.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &falseOW},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args ListLabelsArgs) (*mcp.CallToolResult, any, error) {
			result, err := listProjectLabels(ctx, args, client, resolver)
			return result, nil, err
		})
	}

	if shouldRegister("list_states", workerPlannerFullReviewer, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "list_states",
			Description: "List all states in a project, returning each state's id, name, and group.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &falseOW},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args ListStatesArgs) (*mcp.CallToolResult, any, error) {
			result, err := listStates(ctx, args, client, resolver)
			return result, nil, err
		})
	}

	if shouldRegister("add_label_to_work_item", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "add_label_to_work_item",
			Description: "Attach a label (by name or id) to a work item. Idempotent — returns success if the label is already attached.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &falsePtr, IdempotentHint: true, OpenWorldHint: &falseOW},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args AddLabelArgs) (*mcp.CallToolResult, any, error) {
			result, err := addLabelToWorkItem(ctx, args, client, resolver)
			return result, nil, err
		})
	}

	if shouldRegister("remove_label_from_work_item", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "remove_label_from_work_item",
			Description: "Detach a label (by name or id) from a work item. Idempotent — returns success if the label is already absent.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &truePtr, IdempotentHint: true, OpenWorldHint: &falseOW},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args RemoveLabelArgs) (*mcp.CallToolResult, any, error) {
			result, err := removeLabelFromWorkItem(ctx, args, client, resolver)
			return result, nil, err
		})
	}

	if shouldRegister("create_project_label", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "create_project_label",
			Description: "Create a label definition in a project. Errors if a label with that name already exists (idempotency is the provisioner's job, not this primitive's).",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &falsePtr, IdempotentHint: false, OpenWorldHint: &falseOW},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args CreateProjectLabelArgs) (*mcp.CallToolResult, any, error) {
			result, err := createProjectLabel(ctx, args, client, resolver)
			return result, nil, err
		})
	}

	if shouldRegister("update_project_label", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "update_project_label",
			Description: "Update a label definition in a project. Resolve label by name or id; rename and/or recolor.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &truePtr, IdempotentHint: true, OpenWorldHint: &falseOW},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args UpdateProjectLabelArgs) (*mcp.CallToolResult, any, error) {
			result, err := updateProjectLabel(ctx, args, client, resolver)
			return result, nil, err
		})
	}

	if shouldRegister("delete_project_label", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "delete_project_label",
			Description: "Delete a label definition from a project. Requires confirm=true; errors on missing label.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &truePtr, IdempotentHint: false, OpenWorldHint: &falseOW},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args DeleteProjectLabelArgs) (*mcp.CallToolResult, any, error) {
			result, err := deleteProjectLabel(ctx, args, client, resolver)
			return result, nil, err
		})
	}

	if shouldRegister("provision_standard_labels", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "provision_standard_labels",
			Description: "Idempotently batch-create the standard label taxonomy in one project or across all projects. dry_run:true previews without writing. Re-run is a no-op.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &falsePtr, IdempotentHint: true, OpenWorldHint: &falseOW},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args ProvisionStandardLabelsArgs) (*mcp.CallToolResult, any, error) {
			result, err := provisionStandardLabels(ctx, args, client, resolver)
			return result, nil, err
		})
	}

	if shouldRegister("assign_work_item", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "assign_work_item",
			Description: "Set, add, or remove assignees on a work item by user name, display name, email, or ID. Mode 'set' replaces all assignees, 'add' appends, 'remove' removes. An empty assignees list with mode 'set' clears all assignees.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, IdempotentHint: true},
			InputSchema: assignWorkItemInputSchema(),
		}, func(ctx context.Context, req *mcp.CallToolRequest, args AssignWorkItemArgs) (*mcp.CallToolResult, any, error) {
			result, err := assignWorkItem(ctx, args, client, resolver)
			return result, nil, err
		})
	}

	if shouldRegister("update_work_item", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "update_work_item",
			Description: "Update a work item's editable fields (name, description, priority, state, module) by its project-prefixed identifier (e.g. PROJ-123). Only the fields you provide are changed; omit any field to leave it unchanged. State is resolved by name or ID. Module is resolved by name or ID and assigned via the module-issues join endpoint (not a PATCH field). Description accepts Markdown and is converted to Plane-native rich text.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, IdempotentHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args UpdateWorkItemArgs) (*mcp.CallToolResult, any, error) {
			result, err := updateWorkItem(ctx, args, client, resolver, formatter)
			return result, nil, err
		})
	}

	if shouldRegister("get_work_item", workerPlannerFullReviewer, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "get_work_item",
			Description: "Retrieve a single work item by its project-prefixed identifier (e.g. PROJ-123).",
			InputSchema: getWorkItemInputSchema(),
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args GetWorkItemArgs) (*mcp.CallToolResult, any, error) {
			result, err := getWorkItem(ctx, args, client, formatter)
			return result, nil, err
		})
	}

	if shouldRegister("list_intake_work_items", workerPlannerFullReviewer, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "list_intake_work_items",
			Description: "List a project's Plane Intake queue with optional client-side status filtering. Returns Intake UUIDs, underlying work-item identifiers, canonical statuses, snooze/duplicate metadata, issue fields, and normal work-item visibility.",
			InputSchema: listIntakeWorkItemsInputSchema(),
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args ListIntakeWorkItemsArgs) (*mcp.CallToolResult, any, error) {
			result, err := listIntakeWorkItems(ctx, args, client, resolver, formatter)
			return result, nil, err
		})
	}

	if shouldRegister("get_intake_work_item", workerPlannerFullReviewer, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "get_intake_work_item",
			Description: "Retrieve a Plane Intake record by its project-prefixed underlying work-item identifier (e.g. ASBX-10).",
			InputSchema: getIntakeWorkItemInputSchema(),
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args GetIntakeWorkItemArgs) (*mcp.CallToolResult, any, error) {
			result, err := getIntakeWorkItem(ctx, args, client, resolver, formatter)
			return result, nil, err
		})
	}

	if shouldRegister("accept_intake_work_item", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "accept_intake_work_item",
			Description: "Accept a Plane Intake idea by its project-prefixed identifier (e.g. ASBX-10). Moves the underlying work item out of Triage via the project default state. Verifies the transition actually applied because Plane returns HTTP 200 even when permissions or configuration block it.",
			InputSchema: acceptIntakeWorkItemInputSchema(),
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &falsePtr, IdempotentHint: true, OpenWorldHint: &falseOW},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args AcceptIntakeWorkItemArgs) (*mcp.CallToolResult, any, error) {
			result, err := acceptIntakeWorkItem(ctx, args, client, resolver, formatter)
			return result, nil, err
		})
	}

	if shouldRegister("decline_intake_work_item", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "decline_intake_work_item",
			Description: "Decline a Plane Intake idea by its project-prefixed identifier. The optional reason is recorded as a comment on the underlying work item. Verifies the transition actually applied (Plane returns HTTP 200 no-ops on insufficient permissions).",
			InputSchema: declineIntakeWorkItemInputSchema(),
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &falsePtr, IdempotentHint: true, OpenWorldHint: &falseOW},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args DeclineIntakeWorkItemArgs) (*mcp.CallToolResult, any, error) {
			result, err := declineIntakeWorkItem(ctx, args, client, resolver, formatter)
			return result, nil, err
		})
	}

	if shouldRegister("snooze_intake_work_item", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "snooze_intake_work_item",
			Description: "Snooze a Plane Intake idea until an RFC3339 timestamp. Past timestamps are rejected because Plane hides expired snoozed records from the API entirely. Verifies the snooze deadline was stored.",
			InputSchema: snoozeIntakeWorkItemInputSchema(),
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &falsePtr, IdempotentHint: true, OpenWorldHint: &falseOW},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args SnoozeIntakeWorkItemArgs) (*mcp.CallToolResult, any, error) {
			result, err := snoozeIntakeWorkItem(ctx, args, client, resolver, formatter)
			return result, nil, err
		})
	}

	if shouldRegister("mark_intake_duplicate", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "mark_intake_duplicate",
			Description: "Mark a Plane Intake idea as a duplicate of an existing canonical work item identified by its project-prefixed identifier. Resolves the target to its issue UUID; the target itself is never modified. Verifies the duplicate_to value was stored.",
			InputSchema: markIntakeDuplicateInputSchema(),
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &falsePtr, IdempotentHint: true, OpenWorldHint: &falseOW},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args MarkIntakeDuplicateArgs) (*mcp.CallToolResult, any, error) {
			result, err := markIntakeDuplicate(ctx, args, client, resolver, formatter)
			return result, nil, err
		})
	}

	if shouldRegister("create_intake_work_item", workerPlannerFullReviewer, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "create_intake_work_item",
			Description: "Submit a quick idea to a project's Intake queue. The issue is created directly in Triage with pending status and IN_APP source — distinct from create_task, which creates canonical work items. Returns the Intake record id, underlying issue id, resolved identifier (e.g. ASBX-10), and status.",
			InputSchema: createIntakeWorkItemInputSchema(),
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &falsePtr, IdempotentHint: false, OpenWorldHint: &falseOW},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args CreateIntakeWorkItemArgs) (*mcp.CallToolResult, any, error) {
			result, err := createIntakeWorkItem(ctx, args, client, resolver, formatter)
			return result, nil, err
		})
	}

	if shouldRegister("update_intake_work_item", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "update_intake_work_item",
			Description: "Enrich a pending Plane Intake idea by its project-prefixed identifier. Supported fields are name, description (Markdown converted to rich text), and priority. Every request is written idempotently and then re-read: unsupported or silently ignored fields are reported as errors rather than claimed successes. Pending-only is enforced at decision time — Plane has no conditional-write API, so a concurrent triage transition between the pre-write check and the write is detected and reported by post-write verification rather than prevented.",
			InputSchema: updateIntakeWorkItemInputSchema(),
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &truePtr, IdempotentHint: true, OpenWorldHint: &falseOW},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args UpdateIntakeWorkItemArgs) (*mcp.CallToolResult, any, error) {
			result, err := updateIntakeWorkItem(ctx, args, client, resolver, formatter)
			return result, nil, err
		})
	}

	if shouldRegister("report_progress", workerPlannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "report_progress",
			Description: "Post a progress comment on a work item and optionally transition it to a new state.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, IdempotentHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args ReportProgressArgs) (*mcp.CallToolResult, any, error) {
			result, err := reportProgress(ctx, args, client, resolver)
			return result, nil, err
		})
	}

	if shouldRegister("add_comment", workerPlannerFullReviewer, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "add_comment",
			Description: "Add a comment to a work item by its project-prefixed identifier (e.g. PROJ-123). The body accepts Markdown and is converted to Plane-native rich text.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, IdempotentHint: false},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args AddCommentArgs) (*mcp.CallToolResult, any, error) {
			result, err := addComment(ctx, args, client)
			return result, nil, err
		})
	}

	if shouldRegister("submit_for_review", workerPlannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "submit_for_review",
			Description: "Attach a PR link to a work item, post a comment, and move it to the 'In Review' state.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &falsePtr},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args SubmitForReviewArgs) (*mcp.CallToolResult, any, error) {
			result, err := submitForReview(ctx, args, client, resolver)
			return result, nil, err
		})
	}

	if shouldRegister("create_task", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "create_task",
			Description: "Create a new work item in the specified project with optional description, priority, assignees, labels, and module. The description accepts Markdown (headings, lists, task lists, code blocks, blockquotes, emphasis) and is converted to Plane-native rich text. The module may be a module name or ID; if it cannot be resolved the task is not created.",
			InputSchema: createTaskInputSchema(),
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &falsePtr},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args CreateTaskArgs) (*mcp.CallToolResult, any, error) {
			result, err := createTask(ctx, args, client, resolver, formatter)
			return result, nil, err
		})
	}

	if shouldRegister("list_work_items", plannerFullReviewer, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "list_work_items",
			Description: "List work items in a project with optional filters for state group, state, priority, type, module, assignees, labels, and limit. Assignees, labels, states, and modules may be specified by name or ID and are resolved automatically.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
			InputSchema: listWorkItemsInputSchema(),
		}, func(ctx context.Context, req *mcp.CallToolRequest, args ListWorkItemsArgs) (*mcp.CallToolResult, any, error) {
			result, err := listWorkItems(ctx, args, client, resolver, formatter)
			return result, nil, err
		})
	}

	if shouldRegister("search_work_items", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "search_work_items",
			Description: "Search work items across the workspace by a text query, with optional project filter and limit.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args SearchWorkItemsArgs) (*mcp.CallToolResult, any, error) {
			result, err := searchWorkItems(ctx, args, client, resolver, formatter)
			return result, nil, err
		})
	}

	if shouldRegister("list_comments", plannerFullReviewer, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "list_comments",
			Description: "List all comments on a work item by its project-prefixed identifier (e.g. PROJ-123), sorted by creation time ascending. Returns YAML with author, created_at, and body (HTML converted to Markdown) for each comment.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args ListCommentsArgs) (*mcp.CallToolResult, any, error) {
			result, err := listComments(ctx, args, client)
			return result, nil, err
		})
	}

	if shouldRegister("get_last_comment", plannerFullReviewer, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "get_last_comment",
			Description: "Retrieve the single most recently created comment on a work item by its project-prefixed identifier (e.g. PROJ-123). Returns YAML with author, created_at, and body (HTML converted to Markdown). If no comments exist, returns 'null'.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args GetLastCommentArgs) (*mcp.CallToolResult, any, error) {
			result, err := getLastComment(ctx, args, client)
			return result, nil, err
		})
	}

	if shouldRegister("set_relation", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "set_relation",
			Description: "Create a relation between two work items by their project-prefixed identifiers (e.g. PROJ-123). Valid relation types: blocking, blocked_by, duplicate, relates_to, start_after, start_before, finish_after, finish_before.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, IdempotentHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args SetRelationArgs) (*mcp.CallToolResult, any, error) {
			result, err := setRelation(ctx, args, client)
			return result, nil, err
		})
	}

	if shouldRegister("remove_relation", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "remove_relation",
			Description: "NOT FUNCTIONAL — the Plane API has no relation-removal endpoint for API-key auth. Calls return an error; remove relations via the Plane web UI.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, IdempotentHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args RemoveRelationArgs) (*mcp.CallToolResult, any, error) {
			result, err := removeRelation(ctx, args, client)
			return result, nil, err
		})
	}

	if shouldRegister("list_relations", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "list_relations",
			Description: "List all relations for a work item by its project-prefixed identifier (e.g. PROJ-123). Returns YAML grouped by relation type with resolved identifiers and names.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args ListRelationsArgs) (*mcp.CallToolResult, any, error) {
			result, err := listRelations(ctx, args, client)
			return result, nil, err
		})
	}

	if shouldRegister("set_parent", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "set_parent",
			Description: "Set the parent of a work item by their project-prefixed identifiers (e.g. PROJ-123). The first identifier is the child, the second is the parent.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, IdempotentHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args SetParentArgs) (*mcp.CallToolResult, any, error) {
			result, err := setParent(ctx, args, client)
			return result, nil, err
		})
	}

	if shouldRegister("clear_parent", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "clear_parent",
			Description: "Remove the parent reference from a work item by its project-prefixed identifier (e.g. PROJ-123).",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, IdempotentHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args ClearParentArgs) (*mcp.CallToolResult, any, error) {
			result, err := clearParent(ctx, args, client)
			return result, nil, err
		})
	}

	if shouldRegister("list_children", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "list_children",
			Description: "List all child work items (sub-issues) for a work item by its project-prefixed identifier (e.g. PROJ-123). Returns YAML list with identifier and name for each child.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args ListChildrenArgs) (*mcp.CallToolResult, any, error) {
			result, err := listChildren(ctx, args, client)
			return result, nil, err
		})
	}

	if shouldRegister("move_work_item", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "move_work_item",
			Description: "Move a work item to another project by its project-prefixed identifier (e.g. PROJ-123). Creates a copy in the target project with the same name, description, priority, assignees, labels, and state (matched by name or state group). Optionally deletes the original; otherwise renames it with a MOVED TO prefix, transitions it to a cancelled state, and adds a duplicate relation pointing to the new item.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &truePtr},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args MoveWorkItemArgs) (*mcp.CallToolResult, any, error) {
			result, err := moveWorkItem(ctx, args, client, resolver, formatter)
			return result, nil, err
		})
	}

	if shouldRegister("list_modules", workerPlannerFullReviewer, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "list_modules",
			Description: "List all modules in a project, returning each module's id and name.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args ListModulesArgs) (*mcp.CallToolResult, any, error) {
			result, err := listModules(ctx, args, client, resolver)
			return result, nil, err
		})
	}

	if shouldRegister("set_module", plannerFull, cfg) {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "set_module",
			Description: "Assign a work item to a module by its project-prefixed identifier (e.g. PROJ-123). The module is resolved by name or ID; if it cannot be resolved the call fails with a hard error.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, IdempotentHint: true},
		}, func(ctx context.Context, req *mcp.CallToolRequest, args SetModuleArgs) (*mcp.CallToolResult, any, error) {
			result, err := setModule(ctx, args, client, resolver)
			return result, nil, err
		})
	}
}
