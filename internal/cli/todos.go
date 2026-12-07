package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/digitalex/unison/internal/store"
)

func (a *app) todo(args []string) error {
	if err := dispatcherHelp("todo", args); err != nil {
		return err
	}
	sub := "ls"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	switch sub {
	case "ls", "list":
		return a.todoList(args)
	case "show", "get":
		return a.todoShow(args)
	case "add":
		return a.todoAdd(args)
	case "edit", "update":
		return a.todoEdit(args)
	case "done":
		return a.todoDone(args)
	case "reopen":
		return a.todoReopen(args)
	case "snooze":
		return a.todoSnooze(args)
	case "delete", "rm":
		return a.todoDelete(args)
	}
	return fmt.Errorf("%w: unknown todo subcommand %q", errUsage, sub)
}

func (a *app) accountToken() (string, error) {
	if strings.HasPrefix(a.token, store.UserTokenPrefix) {
		return a.token, nil
	}
	return a.needUserToken()
}

func (a *app) todoList(args []string) error {
	fs := flag.NewFlagSet("todo ls", flag.ContinueOnError)
	status := fs.String("status", store.TodoFilterActive, "active, snoozed, open, done or all")
	mine := fs.Bool("mine", false, "only TODOs assigned to you")
	allAssignees := fs.Bool("all", false, "with --all-workspaces, include teammates' TODOs")
	var toVal string
	hasTo := false
	fs.Func("to", "filter by assignee name or participant id", func(v string) error {
		toVal, hasTo = v, true
		return nil
	})
	allWorkspaces := fs.Bool("all-workspaces", false, "TODOs across all your workspaces (uses `unison login`)")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return fmt.Errorf("%w: todo [ls] [--status active|snoozed|open|done|all] [--mine | --to <Name|ID>] [--all-workspaces [--all]]", errUsage)
	}
	assignee := strings.TrimPrefix(strings.TrimSpace(toVal), "@")
	if *allAssignees {
		if !*allWorkspaces {
			return fmt.Errorf("%w: --all requires --all-workspaces (single-workspace todo ls already shows everyone)", errUsage)
		}
		if *mine {
			return fmt.Errorf("%w: --all and --mine cannot be combined", errUsage)
		}
		if hasTo {
			return fmt.Errorf("%w: --all and --to cannot be combined", errUsage)
		}
	}
	if hasTo {
		if assignee == "" {
			return fmt.Errorf("%w: --to requires a participant name or id", errUsage)
		}
		if *mine {
			return fmt.Errorf("%w: --mine and --to cannot be combined", errUsage)
		}
		if *allWorkspaces {
			return fmt.Errorf("%w: --to cannot be combined with --all-workspaces", errUsage)
		}
	}

	if *allWorkspaces {
		return a.todoListAllWorkspaces(*status, *allAssignees)
	}

	q := url.Values{}
	if *status != "" {
		q.Set("status", *status)
	}
	if *mine {
		q.Set("assignee", "me")
	} else if hasTo {
		q.Set("assignee", assignee)
	}
	suffix := "/todos"
	if enc := q.Encode(); enc != "" {
		suffix += "?" + enc
	}
	var list []store.Todo
	if ok, err := a.call("GET", suffix, nil, &list, false); !ok {
		return err
	}
	if len(list) == 0 {
		a.printf("No TODOs.\n")
		return nil
	}
	for _, td := range list {
		a.printf("%s\n", todoLine(&td))
	}
	return nil
}

func (a *app) todoListAllWorkspaces(status string, includeAll bool) error {
	tok, err := a.accountToken()
	if err != nil {
		return err
	}
	q := url.Values{}
	if status != "" {
		q.Set("status", status)
	}
	if includeAll {
		q.Set("assignee", "all")
	}
	path := "/api/me/todos"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var raw json.RawMessage
	if err := a.clientWithToken(tok).do("GET", path, nil, &raw); err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(raw)
	}
	var list []store.UserTodo
	if err := json.Unmarshal(raw, &list); err != nil {
		return err
	}
	if len(list) == 0 {
		a.printf("No TODOs.\n")
		return nil
	}
	for _, ut := range list {
		a.printf("[%s (%s)]  %s\n", ut.WorkspaceName, ut.WorkspaceID, todoLine(&ut.Todo))
	}
	return nil
}

func (a *app) todoShow(args []string) error {
	args, err := positionalArgs("todo show", args)
	if err != nil {
		return err
	}
	id, err := oneID(args, "todo show <id>")
	if err != nil {
		return err
	}
	var td store.Todo
	if ok, err := a.call("GET", fmt.Sprintf("/todos/%d", id), nil, &td, false); !ok {
		return err
	}
	a.printTodoDetail(&td)
	return nil
}

func (a *app) todoEdit(args []string) error {
	fs := flag.NewFlagSet("todo edit", flag.ContinueOnError)
	patch := map[string]any{}
	fs.Func("title", "new title", func(v string) error {
		patch["title"] = v
		return nil
	})
	fs.Func("body", "new details (Markdown; empty string clears)", func(v string) error {
		patch["body"] = v
		return nil
	})
	fs.Func("to", "reassign to human participant name or ID", func(v string) error {
		trimmed := strings.TrimPrefix(strings.TrimSpace(v), "@")
		if trimmed == "" {
			return fmt.Errorf("--to requires a participant name or id")
		}
		if id, err := parseID(trimmed); err == nil {
			patch["assignee_id"] = id
		} else {
			patch["assignee"] = trimmed
		}
		return nil
	})
	fs.Func("item", "linked backlog item number/ID (0 or none to unlink)", func(v string) error {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" || trimmed == "0" || strings.EqualFold(trimmed, "none") {
			patch["item_id"] = 0
			return nil
		}
		id, err := parseID(trimmed)
		if err != nil {
			return err
		}
		patch["item_id"] = id
		return nil
	})
	fs.Func("pr", `linked GitHub PR URL ("" to unlink)`, func(v string) error {
		patch["pr_url"] = strings.TrimSpace(v)
		return nil
	})
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	id, err := oneID(pos, "todo edit <id> [--title T] [--body B] [--to Name|ID] [--item ID|0] [--pr URL]")
	if err != nil {
		return err
	}
	if len(patch) == 0 {
		return fmt.Errorf("%w: todo edit requires at least one of --title, --body, --to, --item, --pr", errUsage)
	}
	var td store.Todo
	if ok, err := a.call("PATCH", fmt.Sprintf("/todos/%d", id), patch, &td, true); !ok {
		return err
	}
	a.printTodoDetail(&td)
	return nil
}

func parseTodoOption(raw string) (store.TodoOption, error) {
	parts := strings.SplitN(raw, ":", 3)
	if len(parts) < 2 {
		return store.TodoOption{}, fmt.Errorf("option %q must be id:Label[:Description]", raw)
	}
	opt := store.TodoOption{
		ID:    strings.TrimSpace(parts[0]),
		Label: strings.TrimSpace(parts[1]),
	}
	if len(parts) == 3 {
		opt.Description = strings.TrimSpace(parts[2])
	}
	if opt.ID == "" || opt.Label == "" {
		return store.TodoOption{}, fmt.Errorf("option %q needs non-empty id and label", raw)
	}
	return opt, nil
}

func (a *app) todoAdd(args []string) error {
	fs := flag.NewFlagSet("todo add", flag.ContinueOnError)
	to := fs.String("to", "", "human participant name to assign to (required)")
	body := fs.String("body", "", "optional details (Markdown)")
	item := fs.String("item", "", "optional backlog item ID to link")
	pr := fs.String("pr", "", "optional GitHub PR URL to link")
	recommend := fs.String("recommend", "", "id of the recommended --option")
	allowOther := fs.Bool("allow-other", false, "allow a free-text Other choice")
	var options []store.TodoOption
	fs.Func("option", "decision choice as id:Label[:Description] (repeatable)", func(v string) error {
		opt, err := parseTodoOption(v)
		if err != nil {
			return err
		}
		options = append(options, opt)
		return nil
	})
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 || strings.TrimSpace(*to) == "" {
		return fmt.Errorf("%w: todo add <title> --to <Name> [--body B] [--item ID] [--pr URL] [--option id:Label[:Desc]]... [--recommend id] [--allow-other]", errUsage)
	}
	if *recommend != "" {
		found := false
		for i := range options {
			if strings.EqualFold(options[i].ID, strings.TrimSpace(*recommend)) {
				options[i].Recommended = true
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%w: --recommend %q does not match any --option id", errUsage, *recommend)
		}
	}
	req := map[string]any{
		"title":    strings.Join(pos, " "),
		"assignee": strings.TrimPrefix(strings.TrimSpace(*to), "@"),
	}
	if *body != "" {
		req["body"] = *body
	}
	if *item != "" {
		itemID, err := parseID(*item)
		if err != nil {
			return err
		}
		req["item_id"] = itemID
	}
	if *pr != "" {
		req["pr_url"] = *pr
	}
	if len(options) > 0 {
		req["options"] = options
	}
	if *allowOther {
		req["allow_other"] = true
	}
	var td store.Todo
	if ok, err := a.call("POST", "/todos", req, &td, true); !ok {
		return err
	}
	a.printTodoDetail(&td)
	return nil
}

func (a *app) todoDone(args []string) error {
	fs := flag.NewFlagSet("todo done", flag.ContinueOnError)
	note := fs.String("note", "", "completion note (required for agents)")
	pick := fs.String("pick", "", "chosen option id (required for decision TODOs)")
	other := fs.String("other", "", "custom choice text (when allow_other is set)")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("%w: todo done <id> [--pick ID | --other TEXT] [--note N]", errUsage)
	}
	if strings.TrimSpace(*pick) != "" && strings.TrimSpace(*other) != "" {
		return fmt.Errorf("%w: --pick and --other cannot be combined", errUsage)
	}
	id, err := parseID(pos[0])
	if err != nil {
		return err
	}
	if strings.TrimSpace(*note) == "" && a.cfg != nil && a.cfg.Agent && (a.token == "" || a.token == a.cfg.Token) {
		return fmt.Errorf("%w: agents must provide --note \"...\" when marking a TODO done", errUsage)
	}
	payload := store.TodoDoneInput{
		ChoiceID: strings.TrimSpace(*pick),
		Other:    strings.TrimSpace(*other),
		Note:     *note,
	}
	var td store.Todo
	if ok, err := a.call("POST", fmt.Sprintf("/todos/%d/done", id), payload, &td, true); !ok {
		return err
	}
	a.printTodoDetail(&td)
	return nil
}

func (a *app) todoReopen(args []string) error {
	args, err := positionalArgs("todo reopen", args)
	if err != nil {
		return err
	}
	id, err := oneID(args, "todo reopen <id>")
	if err != nil {
		return err
	}
	var td store.Todo
	if ok, err := a.call("POST", fmt.Sprintf("/todos/%d/reopen", id), nil, &td, true); !ok {
		return err
	}
	a.printTodoDetail(&td)
	return nil
}

func (a *app) todoSnooze(args []string) error {
	args, err := positionalArgs("todo snooze", args)
	if err != nil {
		return err
	}
	if len(args) != 2 {
		return fmt.Errorf("%w: todo snooze <id> (1d | 1w | off)", errUsage)
	}
	id, err := parseID(args[0])
	if err != nil {
		return err
	}
	dur := strings.ToLower(strings.TrimSpace(args[1]))
	switch dur {
	case "1d", "1w":
	case "off", "none", "clear":
		dur = store.SnoozeNone
	default:
		return fmt.Errorf("%w: snooze duration must be 1d, 1w or off", errUsage)
	}
	var td store.Todo
	if ok, err := a.call("POST", fmt.Sprintf("/todos/%d/snooze", id), map[string]string{"duration": dur}, &td, true); !ok {
		return err
	}
	a.printTodoDetail(&td)
	return nil
}

func (a *app) todoDelete(args []string) error {
	args, err := positionalArgs("todo delete", args)
	if err != nil {
		return err
	}
	id, err := oneID(args, "todo delete <id>")
	if err != nil {
		return err
	}
	var out map[string]any
	if ok, err := a.call("DELETE", fmt.Sprintf("/todos/%d", id), nil, &out, true); !ok {
		return err
	}
	a.printf("Deleted TODO #%d.\n", id)
	return nil
}

func todoPersonLabel(emoji, name string, id int64) string {
	if name != "" {
		if emoji != "" {
			return emoji + " " + name
		}
		return name
	}
	return fmt.Sprintf("participant %d", id)
}

func todoState(td *store.Todo) string {
	if td.Status == store.TodoStatusDone {
		s := "[done"
		if td.DoneByID != nil {
			s += " by " + todoPersonLabel(td.DoneByEmoji, td.DoneByName, *td.DoneByID)
		}
		if td.DoneNote != "" {
			s += ": " + td.DoneNote
		}
		return s + "]"
	}
	who := todoPersonLabel(td.AssigneeEmoji, td.AssigneeName, td.AssigneeID)
	if td.SnoozedUntil != nil && *td.SnoozedUntil > time.Now().UnixMilli() {
		return fmt.Sprintf("[snoozed → %s until %s]", who, time.UnixMilli(*td.SnoozedUntil).Format("Jan 2 15:04"))
	}
	return fmt.Sprintf("[open → %s]", who)
}

func todoItemNum(td *store.Todo) int64 {
	if td.ItemNumber > 0 {
		return td.ItemNumber
	}
	if td.Item != nil && td.Item.Number > 0 {
		return td.Item.Number
	}
	if td.ItemID != nil {
		return *td.ItemID
	}
	return td.ID
}

func todoLine(td *store.Todo) string {
	var extras []string
	rowID := td.ID
	if td.Kind == store.TodoKindSectionItem {
		rowID = todoItemNum(td)
		if td.SectionName != "" {
			extras = append(extras, fmt.Sprintf("[section: %s]", td.SectionName))
		}
		if td.AnsweredChoice != "" {
			extras = append(extras, fmt.Sprintf("[decision: %s]", td.AnsweredChoice))
		} else if len(td.Choices) > 0 {
			extras = append(extras, fmt.Sprintf("[choices: %s]", strings.Join(td.Choices, " | ")))
		}
	} else {
		if td.ItemID != nil {
			extras = append(extras, fmt.Sprintf("[item #%d]", todoItemNum(td)))
		}
		if td.Decision != nil {
			extras = append(extras, fmt.Sprintf("[decision: %s]", td.Decision.Label))
		} else if len(td.Options) > 0 {
			ids := make([]string, len(td.Options))
			for i, o := range td.Options {
				ids[i] = o.ID
			}
			extras = append(extras, fmt.Sprintf("[options: %s]", strings.Join(ids, " | ")))
		}
	}
	if td.PRURL != "" {
		extras = append(extras, td.PRURL)
	}
	tail := ""
	if len(extras) > 0 {
		tail = "  " + strings.Join(extras, " ")
	}
	return fmt.Sprintf("#%-4d %-36s %s%s", rowID, td.Title, todoState(td), tail)
}

func (a *app) printTodoDetail(td *store.Todo) {
	a.printf("TODO #%d  %s\n", td.ID, td.Title)
	a.printf("State     %s\n", todoState(td))
	if td.CreatorID != nil {
		a.printf("Created   by %s, %s\n", todoPersonLabel(td.CreatorEmoji, td.CreatorName, *td.CreatorID), ago(td.CreatedAt))
	}
	if td.ItemID != nil {
		num := todoItemNum(td)
		if td.Item != nil && td.Item.Title != "" {
			a.printf("Item      #%d %s\n", num, td.Item.Title)
		} else {
			a.printf("Item      #%d\n", num)
		}
	}
	if td.PRURL != "" {
		a.printf("PR        %s\n", td.PRURL)
	}
	if len(td.Options) > 0 {
		otherNote := ""
		if td.AllowOther {
			otherNote = ", allow-other"
		}
		a.printf("Options   (%d%s)\n", len(td.Options), otherNote)
		for _, o := range td.Options {
			rec := ""
			if o.Recommended {
				rec = " (recommended)"
			}
			desc := ""
			if o.Description != "" {
				desc = " — " + o.Description
			}
			a.printf("  - [%s] %s%s%s\n", o.ID, o.Label, rec, desc)
		}
	}
	if td.Decision != nil {
		a.printf("Decision  %s (%s)\n", td.Decision.Label, td.Decision.ChoiceID)
	}
	if td.Body != "" {
		a.printf("\n%s\n", td.Body)
	}
}
