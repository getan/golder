package larkmcp

import (
	"encoding/json"
	"sort"
	"strings"
)

type operation struct {
	Command  []string
	Required []string
}

type definition struct {
	Name, Description, Service string
	Write                      bool
	Operations                 map[string]operation
	Default                    string
	Options                    map[string]any
}

func text(description string) map[string]any {
	return map[string]any{"type": "string", "maxLength": 16000, "description": description}
}
func object(description string) map[string]any {
	return map[string]any{"type": "object", "description": description}
}
func array(description string) map[string]any {
	return map[string]any{"type": "array", "maxItems": 200, "items": map[string]any{}, "description": description}
}
func stringArray(description string) map[string]any {
	return map[string]any{"type": "array", "minItems": 2, "maxItems": 64, "items": map[string]any{"type": "string", "maxLength": 16000}, "description": description}
}
func integer(max int) map[string]any {
	return map[string]any{"type": "integer", "minimum": 1, "maximum": max}
}
func boolean() map[string]any { return map[string]any{"type": "boolean"} }

func options(names string) map[string]any {
	props := map[string]any{}
	for _, name := range strings.Fields(names) {
		props[name] = text("CLI " + strings.ReplaceAll(name, "_", "-"))
	}
	return props
}

func op(command string, required ...string) operation {
	return operation{Command: strings.Fields(command), Required: required}
}
func single(name, description, command, flags string, write bool, required ...string) definition {
	return definition{Name: name, Description: description, Service: "lark", Write: write, Default: "run", Operations: map[string]operation{"run": op(command, required...)}, Options: options(flags)}
}

func definitions() []definition {
	defs := []definition{
		single("doc_search", "Search Feishu documents/Wiki by topic and filters. mine means documents I own; created_by_me means documents I originally created. Empty query may browse by filters. Search v2 requires search:docs:read, not just drive:drive.search:readonly. Returns a bounded page, not a full-corpus scan.", "drive +search", "query doc_types created_since created_until page_token page_size mine created_by_me", false),
		single("doc_read", "Read a Feishu document, outline, section or keyword excerpt. Use scope to avoid fetching a whole large document.", "docs +fetch", "doc scope keyword start_block_id end_block_id detail doc_format", false, "doc"),
		{Name: "drive_write", Description: "Copy a document, spreadsheet, Base or Wiki resource to a specific folder, or create a Drive folder. Copy requires docs:document:copy; use the returned new file token/URL, never assume a failed copy exists. Writes require exact-call host authorization.", Service: "lark", Write: true, Default: "copy", Options: options("url token type name folder_token"), Operations: map[string]operation{
			"copy": op("drive +copy", "name", "folder_token"), "create_folder": op("drive +create-folder", "name"),
		}},
		{Name: "doc_write", Description: "Create, append or replace a specific text/block in a document as the user. Requires confirmed intent; no default full overwrite.", Service: "lark", Write: true, Default: "append", Options: options("doc title content pattern block_id parent_token"), Operations: map[string]operation{
			"create": op("docs +create", "title", "content"), "append": op("docs +update", "doc", "content"), "replace_text": op("docs +update", "doc", "pattern", "content"), "replace_block": op("docs +update", "doc", "block_id", "content"),
		}},
		single("chat_search", "Find Feishu group chats by name/keyword. Resolve an unambiguous chat before sending. Group chats only. It cannot find a one-to-one (p2p) chat; use chat_list with types=p2p.", "im +chat-search", "query page_size page_token", false),
		single("chat_list", "List chats the current user is a member of; it enumerates and cannot search by keyword. Defaults to group chats only; pass types=\"p2p\" or \"group,p2p\" to include one-to-one (p2p) private chats (user identity). p2p rows carry the peer's display name in name and p2p_target_id. Use this to locate a private chat, then read it with chat_history using chat_id or the partner's open_id.", "im +chat-list", "types sort exclude_muted page_size page_token page_all page_limit page_delay user_id_type", false),
		single("message_search", "Search Feishu messages by keyword, chats, sender and time. sender must be an ou_-prefixed open_id and rejects display names (invalid user ID format). Searching a person's display name matches message text only, so a p2p chat whose messages never mention that name will not be found; use chat_list to resolve the chat first.", "im +messages-search", "query chat_id sender start end page_size page_token", false),
		single("chat_history", "Read a bounded page of messages from a specific Feishu group or user chat. Pass exactly one of chat_id or user_id; user_id is the partner's open_id and the CLI resolves the p2p chat_id. The result includes chat_type (group or p2p) and, for p2p, chat_partner. It cannot find a chat by display name; use chat_list to resolve it first.", "im +chat-messages-list", "chat_id user_id start end page_size page_token", false),
		single("message_send", "Send text/Markdown to an exact Feishu chat or user as the logged-in user. The host authorizes the exact recipient and full body according to the active permission mode.", "im +messages-send", "chat_id user_id text markdown", true),
		{Name: "calendar_read", Description: "Read calendar agenda, search events, get event details, list attendees or query free/busy. Times use ISO 8601; pages are bounded.", Service: "lark", Default: "agenda", Options: options("start end calendar_id query attendee_ids page_size page_token event_id type user_id min_duration"), Operations: map[string]operation{
			"agenda": op("calendar +agenda"), "search": op("calendar +search-event"), "get": op("calendar +get", "event_id"), "attendees": op("calendar +list-attendees", "event_id"), "freebusy": op("calendar +freebusy"),
		}},
		{Name: "calendar_write", Description: "Create, update, delete or RSVP to a calendar event. Requires confirmed intent and exact-call host authorization; delete is high risk.", Service: "lark", Write: true, Default: "create", Options: options("calendar_id event_id summary start end description attendee_ids add_attendee_ids remove_attendee_ids apply_to rrule notify rsvp_status"), Operations: map[string]operation{
			"create": op("calendar +create", "summary", "start", "end"), "update": op("calendar +update", "event_id"), "delete": op("calendar +delete", "event_id"), "rsvp": op("calendar +rsvp", "event_id", "rsvp_status"),
		}},
		{Name: "task_read", Description: "Read tasks assigned to me, related tasks, task search and tasklists. Use complete=false for pending 'my tasks'; page limits are bounded.", Service: "lark", Default: "mine", Options: options("complete due_start due_end query page_limit page_token page_all created_by_me followed_by_me include_complete completed assignee creator follower due"), Operations: map[string]operation{
			"mine": op("task +get-my-tasks"), "related": op("task +get-related-tasks"), "search": op("task +search"), "tasklists": op("task +tasklist-search"),
		}},
		{Name: "task_write", Description: "Create, update, complete, reopen or assign a task. Requires confirmed intent and exact-call host authorization.", Service: "lark", Write: true, Default: "create", Options: options("task_id summary description due assignee follower tasklist_id add remove idempotency_key"), Operations: map[string]operation{
			"create": op("task +create", "summary"), "update": op("task +update", "task_id"), "complete": op("task +complete", "task_id"), "reopen": op("task +reopen", "task_id"), "assign": op("task +assign", "task_id"),
		}},
		{Name: "wiki_read", Description: "List Wiki spaces or nodes, or resolve a node. Use page tokens for bounded pages; my_library is a space id, not a document token.", Service: "lark", Default: "spaces", Options: options("space_id parent_node_token page_size page_token node_token"), Operations: map[string]operation{
			"spaces": op("wiki +space-list"), "nodes": op("wiki +node-list", "space_id"), "node": op("wiki +node-get", "node_token"),
		}},
		{Name: "wiki_write", Description: "Create a Wiki space or node, copy one node, or delete a node. Node copy does not copy descendants. Requires confirmed intent and exact-call host authorization; node deletion is high risk.", Service: "lark", Write: true, Default: "node_create", Options: options("space_id parent_node_token title description name node_type obj_type origin_node_token node_token include_children target_space_id target_parent_node_token"), Operations: map[string]operation{
			"space_create": op("wiki +space-create", "name"), "node_create": op("wiki +node-create", "space_id", "title"), "node_delete": op("wiki +node-delete", "node_token"), "node_copy": op("wiki +node-copy", "space_id", "node_token"),
		}},
		{Name: "file_transfer", Description: "Upload or download one explicitly selected workspace file through a Lark/Project CLI command. argv must contain {file} exactly once; the adapter validates the path inside the workspace and substitutes it. No @file or stdin; requires confirmed intent and exact-call host authorization.", Service: "lark", Write: true, Default: "upload", Options: map[string]any{
			"service": text("CLI service: lark or project"), "path": text("workspace-relative file path"), "argv": stringArray("CLI command with exactly one {file} placeholder"), "high_risk": boolean(),
		}, Operations: map[string]operation{
			"upload": op("file upload", "service", "path", "argv"), "download": op("file download", "service", "path", "argv"),
		}},
		{Name: "project_schema", Description: "Discover Feishu Project spaces, work-item types/fields/roles, users and allowed workflow transitions. Project is not Approval.", Service: "project", Default: "projects", Options: options("query project_key work_item_type work_item_id field_query field_keys role_query page_num transition_id"), Operations: map[string]operation{
			"projects": op("project search"), "types": op("workitem meta-types", "project_key"), "fields": op("workitem meta-fields", "project_key", "work_item_type"), "roles": op("workitem meta-roles", "project_key", "work_item_type"), "users": op("user search", "project_key", "query"), "me": op("user me"), "transitions": op("workflow list-state-transitions", "project_key", "work_item_id"), "required": op("workflow list-state-required", "project_key", "work_item_id", "transition_id"), "nodes": op("workflow get-node", "project_key", "work_item_id"), "decode_url": op("url decode", "url"),
		}},
		{Name: "ticket_search", Description: "Search Feishu Project requirements/bugs/tasks in one project/type using a bounded, escaped read-only query. Discover real type/status keys first. assignee only accepts 'me' and filters current_status_operator; it is not a comprehensive participant or watcher search. related=true reports the verified current_status_operator relation and explicitly marks creator/requester/watcher/role coverage as uncovered.", Service: "project", Default: "search", Options: options("project_key work_item_type query assignee status related session_id group_pagination_list limit"), Operations: map[string]operation{"search": op("workitem query", "project_key")}},
		{Name: "ticket_get", Description: "Read a Feishu Project work item by actual ID and project key. Returns its real work-item type; do not assume story/issue.", Service: "project", Default: "run", Options: options("project_key work_item_id fields"), Operations: map[string]operation{"run": op("workitem get", "project_key", "work_item_id")}},
		{Name: "ticket_update", Description: "Update specific Feishu Project fields (title, assignee, priority, dates). Reads current item/schema, stringifies field_value, then reads back; no status-field shortcut.", Service: "project", Write: true, Default: "run", Options: options("project_key work_item_id fields expected"), Operations: map[string]operation{"run": op("workitem update", "project_key", "work_item_id", "fields")}},
		{Name: "ticket_transition", Description: "Perform one allowed Feishu Project state transition or confirm one workflow node. Not Approval approve/reject. Requires exact-call host policy authorization.", Service: "project", Write: true, Default: "state", Options: options("project_key work_item_id transition_id node_id fields"), Operations: map[string]operation{"state": op("workflow transition-state", "project_key", "work_item_id", "transition_id"), "node": op("workflow transition", "project_key", "work_item_id", "node_id")}},
		{Name: "sheet_read", Description: "Inspect workbook/sheet metadata, values, formulas, styles or search for cells. Pick a real sheet and bounded A1 range first; raw cells preserve long identifiers.", Service: "lark", Default: "workbook", Options: options("url spreadsheet_token sheet_id sheet_name range max_chars include find match_case match_entire_cell regex include_formulas"), Operations: map[string]operation{"workbook": op("sheets +workbook-info"), "sheet": op("sheets +sheet-info"), "values": op("sheets +csv-get", "range"), "cells": op("sheets +cells-get", "range"), "search": op("sheets +cells-search", "find")}},
		{Name: "sheet_write", Description: "Write cells or typed tables, replace text, or clear a range. Clear is irreversible; preview and confirm the exact target. Writes require host authorization; readback is not proof of every cell.", Service: "lark", Write: true, Default: "cells", Options: options("url spreadsheet_token sheet_id sheet_name range cells sheets styles find replacement scope match_case match_entire_cell regex include_formulas dry_run"), Operations: map[string]operation{"cells": op("sheets +cells-set", "range", "cells"), "table": op("sheets +table-put", "sheets"), "replace": op("sheets +cells-replace", "find", "replacement"), "clear": op("sheets +cells-clear", "range")}},
		{Name: "sheet_structure", Description: "Create, copy, rename, move, hide, unhide or delete a sub-sheet, or insert rows/columns. Delete is irreversible: resolve the exact sheet_id and workbook first; host authorization is required. Optional dry_run only previews.", Service: "lark", Write: true, Default: "create", Options: options("url spreadsheet_token sheet_id sheet_name title index position count dry_run"), Operations: map[string]operation{"create": op("sheets +sheet-create", "title"), "insert": op("sheets +dim-insert", "position", "count"), "copy": op("sheets +sheet-copy"), "rename": op("sheets +sheet-rename", "title"), "move": op("sheets +sheet-move", "index"), "hide": op("sheets +sheet-hide"), "unhide": op("sheets +sheet-unhide"), "delete": op("sheets +sheet-delete", "sheet_id")}},
		{Name: "base_resolve", Description: "Resolve a Feishu Base URL or search its title; disambiguate the result before querying or writing records.", Service: "lark", Default: "url", Options: options("url title"), Operations: map[string]operation{"url": op("base +url-resolve", "url"), "title": op("base +title-resolve", "title")}},
		{Name: "base_schema", Description: "List Base tables or real field types/options before working with records.", Service: "lark", Default: "tables", Options: options("base_token table_id page_size page_token"), Operations: map[string]operation{"tables": op("base +table-list", "base_token"), "fields": op("base +field-list", "base_token", "table_id")}},
		{Name: "base_record_search", Description: "Read/search a bounded page of Base records by IDs or structured filter; preserve pagination and ignored fields.", Service: "lark", Default: "search", Options: options("base_token table_id record_id json page_size page_token"), Operations: map[string]operation{"search": op("base +record-search", "base_token", "table_id", "json"), "list": op("base +record-list", "base_token", "table_id"), "get": op("base +record-get", "base_token", "table_id", "record_id")}},
		{Name: "base_record_write", Description: "Create/update up to 200 Base records or delete one exact record ID. Reads real field schema, rejects read-only fields, and reports partial/unknown results without replay.", Service: "lark", Write: true, Default: "update", Options: options("base_token table_id record_id json"), Operations: map[string]operation{"create": op("base +record-batch-create", "base_token", "table_id", "json"), "update": op("base +record-batch-update", "base_token", "table_id", "json"), "delete": op("base +record-delete", "base_token", "table_id", "record_id")}},
	}
	for i := range defs {
		d := &defs[i]
		for _, key := range []string{"mine", "created_by_me"} {
			if _, ok := d.Options[key]; ok {
				d.Options[key] = boolean()
			}
		}
		for _, key := range []string{"page_size", "page_num", "limit", "max_chars", "index", "count"} {
			if _, ok := d.Options[key]; ok {
				d.Options[key] = integer(200)
			}
		}
		if _, ok := d.Options["max_chars"]; ok {
			d.Options["max_chars"] = integer(40000)
		}
		if d.Name == "doc_search" {
			d.Options["page_size"] = integer(20)
		}
		if d.Name == "calendar_read" {
			d.Options["page_size"] = integer(30)
		}
		if d.Name == "calendar_write" {
			d.Options["notify"] = boolean()
		}
		if d.Name == "task_read" {
			for _, key := range []string{"complete", "created_by_me", "followed_by_me", "include_complete", "completed", "page_all"} {
				d.Options[key] = boolean()
			}
			d.Options["page_limit"] = integer(40)
		}
		if d.Name == "wiki_read" {
			d.Options["page_size"] = integer(50)
		}
		if d.Name == "wiki_write" {
			d.Options["include_children"] = boolean()
		}
		switch d.Name {
		case "message_search", "chat_history", "chat_search":
			d.Options["page_size"] = integer(50)
		}
		if d.Name == "chat_list" {
			// im +chat-list: --page-size 1-100, --page-limit 1-1000,
			// --page-delay 0-60000 ms (0 disables throttling).
			d.Options["page_size"] = integer(100)
			d.Options["page_limit"] = integer(1000)
			d.Options["page_delay"] = map[string]any{"type": "integer", "minimum": 0, "maximum": 60000}
			d.Options["exclude_muted"] = boolean()
			d.Options["page_all"] = boolean()
		}
		if d.Name == "sheet_structure" {
			d.Options["index"] = map[string]any{"type": "integer", "minimum": 0, "maximum": 200}
		}
		if d.Name == "sheet_structure" || d.Name == "sheet_write" {
			d.Options["dry_run"] = boolean()
		}
		if d.Name == "sheet_write" || d.Name == "sheet_read" {
			for _, key := range []string{"match_case", "match_entire_cell", "regex", "include_formulas"} {
				d.Options[key] = boolean()
			}
		}
		if d.Name == "ticket_search" {
			d.Options["limit"] = integer(50)
			d.Options["related"] = map[string]any{
				"type":        "boolean",
				"description": "When true, searches the verified current_status_operator relation and reports creator/requester/watcher/role coverage as uncovered. It does not claim comprehensive 'related to me' coverage until upstream support is verified.",
			}
			d.Options["assignee"] = map[string]any{
				"type": "string", "enum": []string{"me"},
				"description": "Optional: only the literal 'me' is supported; do not pass a user_key, open_id, email or display name. It matches array_contains(current_status_operator, current_login_user()). Coverage of other roles, collaborators, node owners and watchers is not guaranteed; omit to search without this filter.",
			}
			d.Options["session_id"] = text("Continuation session_id from the previous query. The existing server-side query is continued; other search filters are not reapplied.")
			d.Options["group_pagination_list"] = array("Continuation group_id/page_num from the previous query; provide together with session_id")
		}
		if d.Name == "project_schema" {
			d.Options["url"] = text("Feishu Project URL for decode_url")
			d.Options["field_keys"] = array("Exact field keys")
			d.Options["user_key"] = text("Project user key from user me, required for transitions")
			d.Options["state_key"] = text("Target state/node key for required-fields lookup")
			d.Operations["transitions"] = op("workflow list-state-transitions", "project_key", "work_item_id", "work_item_type", "user_key")
			d.Operations["required"] = op("workflow list-state-required", "project_key", "work_item_id", "state_key")
		}
		if d.Name == "ticket_get" {
			d.Options["fields"] = array("Explicit field keys; omit for the default overview")
		}
		if d.Name == "ticket_update" {
			d.Options["fields"] = array("Objects {field_key,field_value}; arrays/objects are serialized to the CLI string protocol")
			d.Options["expected"] = object("Optional previously observed field-key/value map; refuse if changed")
		}
		if d.Name == "ticket_transition" {
			d.Options["state_key"] = text("Target state key from the selected transition")
			d.Operations["state"] = op("workflow transition-state", "project_key", "work_item_id", "transition_id", "state_key")
			delete(d.Options, "fields") // required fields must be updated/reconfirmed separately
		}
		for _, key := range []string{"json", "cells", "sheets", "styles"} {
			if _, ok := d.Options[key]; ok {
				d.Options[key] = object("Inline typed JSON payload; no @file or stdin references")
			}
		}
		if d.Name == "sheet_write" {
			d.Options["cells"] = array("2D array of typed cell objects: [[{value:...,formula:...}]]")
		}
		if d.Name == "base_schema" {
			delete(d.Options, "page_token")
			delete(d.Options, "page_size")
			delete(d.Options, "offset")
		}
		if d.Name == "base_record_search" {
			delete(d.Options, "page_token")
			d.Options["offset"] = integer(100000)
			d.Options["limit"] = integer(200)
		}
	}
	return defs
}

func (d definition) schema() json.RawMessage {
	names := make([]string, 0, len(d.Operations))
	for name := range d.Operations {
		names = append(names, name)
	}
	sort.Strings(names)
	props := map[string]any{
		"operation": map[string]any{"type": "string", "enum": names, "default": d.Default},
		"options":   map[string]any{"type": "object", "additionalProperties": false, "properties": d.Options},
	}
	required := []string{"options"}
	if d.Write {
		props["confirm"] = map[string]any{"type": "boolean", "const": true, "description": "Execution intent only; the host separately authorizes the exact call under the active permission mode"}
		required = append(required, "confirm")
	}
	b, _ := json.Marshal(map[string]any{"type": "object", "additionalProperties": false, "properties": props, "required": required})
	return b
}
