# agentflow
[![Godoc Reference](https://godoc.org/github.com/omniaura/agentflow?status.svg)](http://godoc.org/github.com/omniaura/agentflow)
[![Go Coverage](https://github.com/omniaura/agentflow/wiki/coverage.svg)](https://raw.githack.com/wiki/omniaura/agentflow/coverage.html)
[![Go Report Card](https://goreportcard.com/badge/github.com/omniaura/agentflow)](https://goreportcard.com/report/github.com/omniaura/agentflow)

A powerful template engine for AI prompt engineering with type-safe variable interpolation and conditional logic.

## Interactive preview

Try the [AgentFlow playground](https://agentflow.systems/) in your browser
or run `af dev ./prompts` to serve a local documentation and test site.
Use the printed loopback URL. The server watches regular .af
files in that tree, skipping hidden entries, symlinks, testdata, vendor and node_modules.
Search by path or prompt text, or drop UTF-8 .af files into the browser.
Each file keeps its own draft for the tab session. Edit the generated fields
or switch to JSON. Fill sample replaces the fixture with example values.
The editor shares its semantic token classifier with the AgentFlow language
server and uses a lightweight grammar while the compiler is busy.

In `af dev`, **Save** or Ctrl/⌘+S writes the selected project file. The
visible tab checks for disk changes about every two seconds and on focus.
Clean files reload in place. If an external edit conflicts with your draft,
copy the draft before discarding it and reloading. The public playground,
examples and dropped files never write to your project. Neither mode runs
generated code, invokes tools or calls a model.

### Save and run prompt cases

Select a project file, save any edits, then choose a prompt by its unique
`.title`. Set the JSON inputs, inspect the output, name the case and click
**Save case**. This appends the inputs and rendered text to a JSON array
beside the source, for example `prompts/greeting.af.test.json`. Use
synthetic fixtures because both inputs and output are stored in plain text.

```json
[{"name":"first visit","prompt":"Greeting","inputs":{"name":"Ada"},"want":"Hello Ada!"}]
```

Reload saved inputs from **Cases**. To intentionally change a baseline,
review and edit its `want` value in the JSON file. A name must be unique
within its prompt. Run `af test` from the project root, `af test ./prompts`
for one directory tree or `af test prompts/greeting.af` for a single file.
The runner compares exact text with browser-style LF line endings and exits
nonzero on mismatches, missing prompts, invalid fixtures or no cases.

The preview interprets scalar variables, nested fields, literal comparisons and bounded loops.
Each title renders in order with a blank line between prompts. The local server resolves tools and patterns from the same directory in the project. Declarations are indexed even when a
standalone file needs external SQL or sibling definitions to generate. Use
`af gen prompts` and package tests for complete project bindings.

Both versions share [a templ component](internal/studio/page.templ) and the
Go parser and generator. Run `go generate ./internal/studio` after editing
the template, then `sh scripts/build-site.sh` to build the public static site
into dist. Only the public version uses a WebAssembly worker.

### Offline prompt checks

```sh
af inputs greeting.af > fixture.json
# Edit fixture.json, then render the exact text without adding a newline.
af render greeting.af --inputs fixture.json > prompt.txt
af tokens prompt.txt --json --max 4096
```

Use `-` for stdin in place of a file. The preview accepts up to 64 KiB of
template and JSON combined. Use generated Go for field-to-field comparisons
and package-specific dependencies. Token counting accepts up to 4 MiB of UTF-8
text, defaults to `o200k_base`, and supports `--encoding cl100k_base`. It counts
text only, excluding provider-specific chat framing and tool schemas. A positive
`--max` makes an over-budget count exit nonzero after printing the count.

## Table of Contents

- [Installation](#installation)
- [Quick Start](#quick-start)
  - [A new agent backend](#a-new-agent-backend)
- [AgentFlow (.af) Syntax](#agentflow-af-syntax)
  - [Titles](#titles)
  - [Variables](#variables)
  - [Type System](#type-system)
  - [Conditional Blocks](#conditional-blocks)
  - [Nested Variables](#nested-variables)
  - [Comments and Text](#comments-and-text)
  - [Tools](#tools)
  - [Routes](#routes)
  - [Structured Outputs](#structured-outputs)
  - [Agents](#agents)
  - [Subagent tasks and the workspace](#subagent-tasks-and-the-workspace)
  - [Coding agents and computers](#coding-agents-and-computers)
- [Examples](#examples)
  - [Basic Variables](#basic-variables)
  - [Typed Variables](#typed-variables)
  - [Conditional Prompts](#conditional-prompts)
  - [Complex Nested Structures](#complex-nested-structures)
- [Generated Code](#generated-code)
- [go:generate Workflow](#gogenerate-workflow)
- [Checking Generated Code in CI](#checking-generated-code-in-ci)
- [LSP Server](#lsp-server)
- [Agent Skills](#agent-skills)
- [Ejecting the Runtime](#ejecting-the-runtime)
- [Upgrading](#upgrading)
- [CLI Usage](#cli-usage)
- [Releases](#releases)

## Installation

    go install github.com/omniaura/agentflow/cmd/af@latest

As of go 1.24 you can now use `af` as a go tool:

    go get -tool github.com/omniaura/agentflow/cmd/af@latest

This installs `af` scoped to your go project and you call it using `go tool af`

## Quick Start

Create a simple prompt template:

```af
.title Greeting
Hello <!name>! Welcome to <!platform>.

.title Personalized Message  
<?premium bool>
Thanks for being a premium user! You have access to all features.
<else>
Consider upgrading to premium for additional features.
</premium>
```

Generate Go code:

    af gen prompts examples/

Or, if you pin AgentFlow as a project-scoped Go tool:

    go tool af gen prompts examples/

### A new agent backend

    af new support-bot --module example.com/support-bot

creates a Go module that serves an agent over HTTP, with its conversations in Postgres:

- `assistant.af` declares the agent and a tool, and `assistant_af.go` is already generated from it.
- `main.go` applies afthread's migrations (`afthreadpg.Migrate`), runs an `afthread.Worker`, and serves `afthread.Server` at `/threads`.
- `tools.go` implements the tool.

Set `DATABASE_URL`, `ANTHROPIC_API_KEY` (or `OPENAI_API_KEY` and `OPENAI_MODEL`) and `APP_TOKEN`, then `go run .`. Its README has the `curl` commands to start a thread and stream an answer. `owner` in `main.go` lets in one user holding `APP_TOKEN`: replace it with your authentication.

## AgentFlow (.af) Syntax

AgentFlow uses a simple but powerful syntax for creating dynamic prompt templates with type-safe variable interpolation.

### Comments

Single-`#` lines document templates without rendering into generated output. Markdown headings that start with `##`, or with a single `#` followed by an emoji, still render as normal text.

```af
.title System Prompt
# Internal note for maintainers only.
## Rendered Heading
You are a helpful assistant.
```

### Titles

Titles define distinct prompt sections within a file. Each title becomes a separate Go function.

```af
.title System Prompt
You are a helpful assistant.

.title User Greeting
Hello <!user_name>, how can I help you today?
```

**Generated Go:**
```go
type SystemPrompt struct{}
func (input *SystemPrompt) String() string { /* ... */ }

type UserGreeting struct {
    UserName string
}
func (input *UserGreeting) String() string { /* ... */ }
```

### Variables

Variables are interpolated using the `<!variable_name>` syntax:

```af
Hello <!name>! You have <!count> messages.
```

Variables support dot notation for nested structures:

```af
Welcome <!user.name>! Your email is <!user.email>.
```

### Type System

AgentFlow supports a rich type system with explicit type annotations and intelligent type caching.

#### Supported Types
- `string` (default)
- `int` 
- `bool`
- `float32`
- `float64`

#### Type Declaration and Caching

Variables can be declared with explicit types on first use:

```af
User <!username> has <!count int> messages and is <!active bool> status.
Message Count: <!count>
Active Status: <!active>
```

**Key Features:**
- **Type Declaration**: `<!count int>` - declares variable with type
- **Type Caching**: `<!count>` - subsequent references reuse the cached type
- **Automatic Conversion**: Generates appropriate `strconv.Itoa()` and `strconv.FormatBool()` calls

**Generated Go:**
```go
type Example struct {
    Username string
    Count    int      // ✅ Correctly typed
    Active   bool     // ✅ Correctly typed  
}

func (input *Example) String() string {
    var b strings.Builder
    var0 := strconv.Itoa(input.Count)  // ✅ Efficient reuse
    // ... both references use var0
}
```

### Conditional Blocks

Conditional blocks allow content to be included based on variable values:

```af
<?user.premium bool>
Welcome premium user! You have access to all features.
Your tier: <!user.subscription.tier int>.
<else>
Welcome! Upgrade to premium for more features.
</user.premium>
```

**Syntax:**
- `<?variable_name>` - Start conditional block
- `<else>` - Alternative content (optional)
- `</variable_name>` - End conditional block

**Conditional Logic:**
- `string` variables: included if not empty (`!= ""`)
- `int` variables: included if not zero (`!= 0`) 
- `bool` variables: included if true

### Nested Variables

AgentFlow supports complex nested data structures:

```af
<?memory.long>
## Long Term Memory
<!memory.long>
</memory.long>

<?script.name>
Working on: <!script.name> (<!script.type> project)
</script.name>
```

**Generated Go struct:**
```go
type Template struct {
    Memory struct {
        Long  string
        Short string
    }
    Script struct {
        Name string
        Type string
    }
}
```

### Comments and Text

All text outside of special syntax is treated as literal content. AgentFlow preserves whitespace and formatting exactly as written.

```af
This is literal text that will be included as-is.

Variables like <!name> are interpolated.
But this <text> is just literal text.
```

### Tools

A `.tool` section declares a tool an LLM can call. AgentFlow generates its JSON Schema, a typed `Args` struct and a strict decoder from one declaration, so the schema the model sees and the struct your handler reads can't drift apart.

```af
.tool offer_refund
.param order_id The order to refund.
.param reason enum(damaged, late, wrong_item, other) Why the customer wants a refund.
.param lines[].sku The line's SKU.
.param lines[].quantity int How many units to refund.
.param note? A note for the support team.

Show the customer a refund offer they must accept.
```

Lines starting with a directive declare the tool. Everything else in the section is the description the model reads.

Parameters work like `<!variables>`: nothing is declared up front, and AgentFlow infers the structure from what you write.

- `.param <name> [type] [description]` declares a parameter. The type defaults to `string`.
- A `?` on the name or the type makes a parameter optional: `.param note? ...` or `.param limit int? ...`.
- Types: `string`, `int`, `float`, `bool`, `enum(a, b, c)`, `object`, `any`, or `[]` of any of them.
- Dotted names imply objects: `.param filter.since` makes `filter` an object, and `.param lines[].sku` makes `lines` an array of objects. An implied object is required when any of its properties is. To give it a description or make it optional, declare it too, anywhere in the section: `.param lines? []object Refund only these lines.`
- `.maxbytes <n>` caps the size of the arguments (default 64 KiB).

`af lint` warns (AF012) when a description starts with what looks like a misspelled type, such as `strng`.

**A schema written by hand.** The generated schema lists properties in `.param` order and closes the object with `"additionalProperties": false`. When a model was trained on an exact schema, write it after `.schema`. The model sees it byte for byte, and it may run over the lines that follow until the JSON is whole. The `.param` lines still define the arguments' Go type and check each call, and `.schema` must name the same properties and required ones, with types they decode: a `"type"` the `.param` refuses, such as `"string"` for an `int`, is an error, and a typed property must also give an enum's `"enum"`, an array's `"items"`, and an object's properties and `"required"` as its `.param` lines do. A property with neither `"type"` nor `"enum"`, such as an `anyOf`, isn't checked:

```af
.tool run_code
.param code The program to run.
.schema {"type": "object", "properties": {"code": {"type": "string",
  "description": "The program to run."}}, "required": ["code"]}

Run a program in the sandbox.
```

**Tools without an agent.** A `.toolset` section names tools that a host's own model loop runs without an agent. It may list tools, agents, which run as subagent tasks, and the built-ins `read_file` and `list_files`:

```af
.toolset fast_code
.tools code_task, read_file, list_files

The orchestrator's tools, for a host that runs its own model loop.
```

For `.toolset fast_code`, the generated code has:

- `FastCodeToolsetSpecs`, the tools as `[]afagent.ToolSpec`. A subagent takes a task with optional `inputs` and a `label`.
- `FastCodeToolsetTasks`, the names of its subagent tools, for `afagent.WithWorkspace`.
- `FastCodeToolset`, an interface with a method per declared tool.
- `FastCodeDispatcher`, with a `Tools` field for the declared tools and a func field per subagent, such as `CodeTask`, which you set with `AsTool` or `AsToolWith`. Its `Dispatch(ctx, call)` decodes each call and runs it:
  - a declared tool's method
  - a subagent, as a task through `afagent.DispatchTask`
  - `read_file` and `list_files`, on the workspace of `ctx`

  Its `TaskCall(call)` reports the task calls.
- `DispatchFastCode(ctx, tools, call)`, generated when the toolset lists only declared tools.

[Hosts with their own model loop](#subagent-tasks-and-the-workspace) run it with `afagent.RunBatch`.

A section ends at the next `.title` or `.tool` line.

**Generated Go:**

```go
type OfferRefundArgs struct {
	OrderId string                 `json:"order_id"`
	Reason  string                 `json:"reason"`
	Lines   []OfferRefundArgsLines `json:"lines,omitempty"`
}

const (
	OfferRefundReasonDamaged   = "damaged"
	OfferRefundReasonLate      = "late"
	// ...
)

var OfferRefundTool = &aftool.Def[OfferRefundArgs]{Name: "offer_refund", Description: "...", Schema: ..., Shape: ...}
```

Use the definition to advertise the tool and to decode each call:

```go
tools := []json.RawMessage{OfferRefundTool.OpenAI()} // or OfferRefundTool.Anthropic()

args, err := OfferRefundTool.Decode(call.Arguments)
if err != nil {
	return err.Error() // e.g. offer_refund: invalid arguments: reason: "meh" is not one of damaged, late, wrong_item, other
}
```

`Decode` rejects arguments that are too large, unknown or missing properties, null required values, wrong types and values outside an enum. Every error is an `*aftool.ArgsError` worded for the model, so you can return it as the tool result and let the model fix its call. The runtime package `github.com/omniaura/agentflow/runtime/aftool` has no dependencies.

#### Generate an MCP server

Choose an explicit `.toolset` and run the prompt generator first. The MCP
generator takes the exported Go prefix. For example, `.toolset fast_code`
from `examples/tasks` has prefix `FastCode`.

```sh
af gen prompts .
af gen mcp FastCode --dir ./tasks
go get github.com/mark3labs/mcp-go/server@v0.49.0
af gen mcp FastCode --dir ./tasks --check
```

The generated `tasks/FastCode_mcp.gen.go` uses the toolset's input schemas
and dispatcher. Wire a dispatcher in your application and choose the transport.
For example, a local stdio server can use the following code with your own
`runTask` implementation and the `server` package above.

```go
d := &tasks.FastCodeDispatcher{CodeTask: runTask}
s, err := tasks.NewFastCodeMCPServer(d, "1.0.0")
if err != nil {
    return err
}
return server.ServeStdio(s)
```

Every tool in that set is advertised. Choose a dedicated set for the intended
client. Supply authorization, workspace and concurrency limits in your host.
Keep secrets out of tool output. The adapter reports dispatch failures as tool
errors and leaves transport authentication to the host. It opens no network
ports. Projects that skip this command need no MCP SDK dependency.

Run `bash scripts/check-mcp.sh` from the AgentFlow checkout to generate a
disposable consumer, list its tools and exercise valid and invalid calls
through an in-process MCP client.

#### Tools written in SQL

A tool that is one database query needs no Go at all:

```af
.tool find_notes
.param text The words to look for.
.auth owner_id

Finds the caller's notes that contain the text.

.sql :many
SELECT id, body, pinned FROM notes
WHERE owner_id = @owner_id AND strpos(lower(body), lower(@text)) > 0
```

`af gen` hands the query to sqlc as `FindNotesTool`, so a sqlc config must read the file's `_af.sql`. It then generates the tool from sqlc's output:
- **Parameters:** inferred from the query's arguments. Integers become `integer`, text stays `string`, and database types such as `pgtype.UUID` or `time.Time` are parsed from strings. Nullable arguments such as `sqlc.narg('done')` are optional and stay NULL when left out. `.param` is only needed for a description or a narrower type.
- **Caller arguments:** `.auth owner_id` takes the argument from the caller, so the model can't see or set it.
- **Implementation:** a `<File>SQLTools` struct implements the tools:

```go
tools := &AssistantSQLTools{
	Queries: db.New(pool),
	// The caller your auth middleware put in the context.
	Caller: func(ctx context.Context) (Caller, error) { return callerFrom(ctx) },
}
agent := &NotesAgent{Model: model, Tools: tools} // or embed it next to Go tools
```

A query you already have in a sqlc query file needs no copy. Link it with `.sqlc`:

```af
.tool finish_todo
.sqlc db/queries.sql SetTodoDone
.auth owner_id

Marks one of the caller's todos done or not done.

.tool search_todos
.sqlc db/search.sql
.auth owner_id

Finds the caller's todos whose title contains the text.

.tool list_todos
.sqlc ListTodos
.auth owner_id

Lists the caller's todos.
```

- `.sqlc file.sql Query` runs that query of the file. The path is relative to the `.af` file.
- `.sqlc file.sql` runs the file's only query, or the one named after the tool (`search_todos` runs `SearchTodos`).
- `.sqlc Query` runs a query sqlc generated from any of its files (`db.Query` names its package).

The file stays yours: `af gen` checks that a sqlc config reads it and that `sqlc generate` has generated the query, but doesn't write it or run sqlc for it. Parameters, `.auth` and `<File>SQLTools` work as for `.sql`, and go to definition on a `.sqlc` line opens the query.

Results are returned as follows:

| Query | The model receives |
| --- | --- |
| `:one` | the row, as JSON |
| `:many` | the rows, as JSON (`[]` when there are none) |
| `:exec` | `{"ok":true}` |
| `:execrows` | `{"rows_affected":n}` |
| no row, or zero rows changed | a `not found` error (another owner's row looks the same as a missing one) |
| a database or caller failure | `internal error` or `unauthorized` (`*aftool.Error`; the cause stays available to `OnEvent` and logs) |

### Routes

A `.route` section serves a [sqlc](https://sqlc.dev) query over HTTP. You write the SQL. sqlc generates the typed query. One line of `.af` generates the handler: authentication, argument binding, strict decoding, the query call, and the JSON response or error.

```af
.route POST /todos CreateTodo
.auth owner_id
.status 201
Creates a todo for the caller.

.route GET /todos/{id} GetTodo
.auth owner_id

.route GET /todos ListTodos
.auth owner_id

.route DELETE /todos/{id} DeleteTodo
.auth owner_id

.route GET /stats/count CountTodos
.public
```

`.route <METHOD> <path> <Query>` names a query sqlc generated. AgentFlow finds `sqlc.yaml` (or `sqlc.yml` or `sqlc.json`) at or above the `.af` file, or anywhere in the module, and reads the queries from sqlc's Go output. If several sqlc packages define the same name, qualify it as `pkg.Query`.

Nothing else is declared. Each query argument is bound by name, with `user_id`, `userId` and `UserID` all treated as one name, in this order:

1. a `{path}` parameter
2. an `.auth` name, read from the authenticated caller
3. the JSON body, or the query string for `GET`, `HEAD` and `DELETE`

Arguments named by the path or by `.auth` never come from the request body, so a client can't set `owner_id`.

When the API's name for an argument differs from the query's, `.bind arg = name` reads the argument from `name` instead. It follows the same order: a `{name}` path parameter when the path has one, otherwise the body or query string field `name`. The query's own name then no longer matches, so an existing API can keep its names over a query written for another:

```af
.route POST /todos/{todo_id}/status SetTodoDone
.auth owner_id
.bind id = todo_id
.bind done = completed
```

| Directive | Meaning |
| --- | --- |
| `.auth a, b` | Arguments read from the caller's fields. |
| `.bind arg = name` | Read argument `arg` from the path parameter or field `name`. |
| `.public` | Skip authentication. Routes authenticate by default. |
| `.status 201` | The success status. |
| `.maxbytes n` | Cap the request body (default 1 MiB). |
| `.empty [4xx] message` | The error when a `:one` query finds no row, or an `:execrows` query changes none (default `404 not found`). |
| `.empty 2xx response` | A success there instead: JSON (`.empty 200 {"note": null}`), a func of the package that makes it (`.empty 200 draftDefault`), or no body (`.empty 204`). |
| `.wrap key` | Respond with a `:one` or `:many` result as the one field of an object: `.wrap notes` gives `{"notes": [...]}`. |
| `.prepare fn` | Pass the decoded arguments to `fn`, a func of the package, before the query: to trim, default, derive or check them. |
| `.map fn` | Respond with what `fn`, a func of the package, makes of the result: each row, or all of them when it takes a slice, with the caller or request when it takes them. |
| `.cache 5m` | Let caches keep a `GET` result, for at most a year: `private, max-age=300` (with `Vary: Authorization, Cookie`), or `public, max-age=300` on a `.public` route. Any other value is sent as written: `.cache no-cache`. |

The text that isn't a directive becomes the handler's doc comment.

**Shaping the response in Go.** When the response isn't the row, as when it renames fields, computes a URL or hides a column, write the mapping as a plain func and name it with `.map`. The handler stays generated: authentication, decoding, errors and caching.

```af
.route GET /cards ListTodos
.auth owner_id
.map todoCard
.wrap cards
```

```go
func todoCard(t db.Todo) TodoCard {
	status := "open"
	if t.Done {
		status = "done"
	}
	return TodoCard{ID: t.ID, Title: t.Title, Status: status, URL: fmt.Sprintf("/todos/%d", t.ID)}
}
```

The func's signature says what the handler passes it, so there is nothing more to declare:

| The func takes | It gets |
| --- | --- |
| the row's type | one row, or each row of a `:many` result |
| a slice of it | all the rows at once, to group, count or wrap them as you like |
| `Caller` | the authenticated caller, to shape the response for them |
| `context.Context`, `*http.Request` | the request's context, or the request |

It returns the response, or the response and an `error`. An error fails the request as `WriteError` writes it: return a go-kit `errs` error for a status of your own. For example, a board of the caller's todos in columns:

```af
.route GET /board ListTodos
.auth owner_id
.map todoBoard
```

```go
func todoBoard(ctx context.Context, c Caller, todos []db.Todo) (TodoBoard, error) {
	if len(todos) > maxBoard {
		return TodoBoard{}, errBoardTooBig.New(ctx)
	}
	b := TodoBoard{Owner: c.OwnerID, Open: []TodoCard{}, Done: []TodoCard{}}
	// ... one card per todo, in its column
	return b, nil
}
```

`af gen` reports, at its line, a `.map` that names no func of the package, or one whose signature doesn't fit.

**Preparing the arguments in Go.** When the input needs more than schema constraints, such as trimming, a default, a derived value or a check against the caller, write it as a func that takes a pointer to the query's arguments and name it with `.prepare`. It runs after the request is bound and decoded and before the query:

```af
.route POST /notes CreateNote
.auth owner_id
.prepare tidyNote
```

```go
func tidyNote(p *db.CreateNoteParams) {
	p.Body = strings.TrimSpace(p.Body)
}
```

As with `.map`, its signature says the rest. It may also take the `Caller`, the request's `context.Context` or the `*http.Request`. It may return an `error`, which fails the request before the query runs; return a go-kit `errs` error, such as `afhttp.ErrInvalidRequest.New(ctx).Field("title", "is too long")`, for a 400 that names the field. Checks the database can make are still better as constraints, which SQL tools report too.

Responses of authenticated `:one` and `:many` routes, errors included, are sent with `Cache-Control: no-store` unless `.cache` says otherwise, so no browser or proxy keeps one caller's data. A `.cache` duration goes on successful responses only, so an error is never cached. On an authenticated route it also adds `Vary: Authorization, Cookie`: a browser shares one private cache between the accounts signed in to it, and this makes it ask again after a switch of accounts.

**Checks in SQL, failures with `.empty`.** A handler that loads a row to check who owns it, a limit or a state, then writes, can usually be one statement whose `WHERE` holds the checks. `.empty` names what an empty result means:

```af
.route POST /notes/{id}/copies CopyNote
.auth owner_id
.status 201
.empty 409 that note is not yours, or you already have 5 notes
.sql :one
INSERT INTO notes (owner_id, body)
SELECT src.owner_id, src.body FROM notes src
WHERE src.id = @id AND src.owner_id = @owner_id
  AND (SELECT count(*) FROM notes WHERE owner_id = @owner_id) < 5
RETURNING *
```

Ownership and state checks in the `WHERE` of an `UPDATE` or `DELETE` hold under concurrent requests, because Postgres re-checks them on the row it locks. A `count(*)` limit doesn't: two inserts at once can both see 4 notes. The read-then-write handler it replaces has the same gap, so a limit that must hold exactly needs a lock or a trigger. `.empty` on a SQL tool sets what the model is told instead of `not found`: `.empty no note of yours has that id`.

**When no row isn't an error.** Some reads have an answer when nothing matches, and some writes are fine when nothing changes: no latest note, a draft that falls back to defaults, a delete that a retry repeats. A 2xx status makes `.empty` that success:

```af
.route GET /notes/latest LatestNote
.auth owner_id
.wrap note
.empty 200 {"note": null}

.route DELETE /notes/{id} DeleteNote
.auth owner_id
.empty 204
```

The JSON is sent as written: `.map` and `.wrap` shape rows, so write the object the client should get. For a response that needs Go, name a func of the package instead, `.empty 200 draftDefault`. Like a `.map` func, its signature says what it gets: any of the query's arguments, the `Caller`, the `context.Context` or the `*http.Request`. It returns the response, optionally with an `error` that fails the request.

**API docs with swag.** In a module that requires `github.com/swaggo/swag`, generated handlers carry swag annotations, so `swag init` documents them next to the hand-written ones:
- the summary and description;
- a tag named after the `.af` file;
- path and query parameters typed from the query's arguments;
- the JSON body, as a named type;
- the success type, including `.wrap` and the `.map` func's result;
- the error responses `errs.Error` can return;
- `@Security`, on authenticated routes, using the nearest `@securityDefinitions` above the file, or the module's only one.

When a successful `.empty` shares the normal response's status, its body can
have a different shape. Swagger 2.0 cannot express a union, so that status uses
an unconstrained schema (`any`) rather than an inaccurate row-only schema. Its
response description names both variants, and the operation's
`x-agentflow-response-variants` extension records their Go types or literal JSON.
Responses with different statuses keep their separate schemas.

There's nothing to declare: annotations appear when the module uses swag. Error responses refer to go-kit's `errs.Error`, an external package, so run `swag init` with `--parseDependency`.

**Writing the query in the route.** End a route with `.sql` and its sqlc command, and write the query below it. The endpoint and its SQL then live in one place:

```af
.route PATCH /notes/{id} UpdateNote
.auth owner_id
Replaces a note's body. The server sets updated_at.
.sql :execrows
UPDATE notes SET body = @body, updated_at = now()
WHERE id = @id AND owner_id = @owner_id
```

`af gen` writes the queries of `notes.af` to `notes_af.sql`. Add that file, or its directory, to the `queries` of your `sqlc.yaml`. When the queries change, `af gen` runs `sqlc generate` (if `sqlc` is on PATH; `--sqlc=never` turns that off), then generates the handlers from sqlc's output. One command takes you from SQL to a running endpoint. `af check` reports a `_af.sql` that is missing or out of date, a `sqlc.yaml` that doesn't read it, and queries sqlc hasn't generated yet. Values the server sets, such as `updated_at`, belong in the SQL (`now()`), not the request.

| Query kind | Response |
| --- | --- |
| `:one` | the row as JSON, or 404 when there is none |
| `:many` | a JSON array, `[]` when empty |
| `:exec` | 204 |
| `:execrows` | 204, or 404 when no row changed |

Bodies reject unknown fields and trailing data. sqlc's `[]byte` json and jsonb arguments take raw JSON.

**Generated Go:** a `TodosQueries` interface that sqlc's `*Queries` satisfies (and a test fake can), and a `TodosRoutes` type:

```go
type Caller struct{ OwnerID string } // the fields .auth names read

routes := &TodosRoutes{
	Queries: db.New(pool),
	Auth: func(r *http.Request) (Caller, error) { return authenticate(r) },
	// OnError is optional: plug in your own error format and logging.
}
routes.Register(mux)
```

Errors are [go-kit errs](https://github.com/omniaura/go-kit/tree/main/errs) errors, written as its JSON:

```json
{"fields":{"id":"invalid value \"abc\""},"message":"invalid request","code":"invalid_request","ref":"d3f1...","action":"fix_input","status":400}
```

The runtime declares a factory for each failure: `ErrInvalidRequest` (400, with a field for each bad input), `ErrTooLarge` (413), `ErrUnauthorized` (401, when `Auth` fails), `ErrNotFound` (404), `ErrConflict` (409, for a unique violation) and `ErrModelFailed` (502). Any other query failure is `errs.Unknown`, a 500 whose message says nothing of the cause.

Validate input with constraints in the schema, not Go code: a `NOT NULL` or `CHECK` violation is a 400 `ErrInvalidRequest`. The field is the column, when the driver names it or a `CHECK` has Postgres's default name. Bound lengths with a `CHECK`, not `varchar(n)`: Postgres reports its overflow without a column, like other data errors that reading stored data raises too, and those stay 500. For example:

```sql
body text NOT NULL CHECK (body <> '') CHECK (length(body) <= 2000)
```

```json
{"message": "invalid request", "code": "invalid_request", "status": 400, "fields": {"body": "is invalid"}}
```

SQL tools tell the model the same thing (`invalid request; body is invalid`), so it can fix the call, and say only `internal error` for failures it can't fix. `Auth` and `Prepare` can return your own errs factories, and they are written as they are. The cause goes to errs's log and sinks with the `ref`, never to the client. The runtime is `github.com/omniaura/agentflow/runtime/afhttp`, which depends only on `go-kit/errs`. See [`examples/routes`](examples/routes), which is tested against Postgres in CI.

### Structured Outputs

An `.output` section declares the JSON a model must answer with. Declare the fields once. AgentFlow generates the Go struct, a strict JSON Schema for OpenAI and Anthropic structured outputs, a strict decoder, and a description of the fields you can drop into the prompt, so the prompt, the schema and the struct can't drift apart.

```af
.title Judge

Decide whether this task is worth saving as a workflow. Answer with:
<!fields>

.output task_value_check
.field repeatable bool Would the person want this exact task done again?
.field confidence float 0 to 1, how sure you are.
.field why One short sentence citing the evidence.
.field cadence? enum(daily, weekly, monthly) How often it would run.
.field sources[].name The app or site the task reads.
```

`.field` lines follow the `.param` rules: types default to `string`, `?` makes a field optional, and dotted names imply objects. Strict structured outputs require every field, so an optional field is required but may be `null`. For the same reason, `.output` rejects `any` and objects with no declared fields.

```go
judge := Judge{Fields: TaskValueCheckSchema.Fields}
// OpenAI: response_format = TaskValueCheckSchema.OpenAI()
// Anthropic: output_config.format = TaskValueCheckSchema.Anthropic()
verdict, err := TaskValueCheckSchema.Decode(answer) // TaskValueCheckOutput
```

`Fields` reads like this:

    - "repeatable" (true or false): Would the person want this exact task done again?
    - "cadence" (one of "daily", "weekly", "monthly", or null): How often it would run.

### Agents

An `.agent` section turns a prompt and the file's tools into a tool-calling agent. AgentFlow generates the loop: send the conversation, decode each tool call with its `.tool` decoder, run your method, send the results back, and stop when the model answers.

```af
.title Support

You are a support agent for <!shop>. Look orders up before answering
questions about them. Offer a refund only for damaged or late orders.

.tool lookup_order
.param order_id The order ID, as printed on the receipt.

Load one order by ID. Returns its status and total.

.tool offer_refund
.param order_id The order to refund.
.param reason enum(damaged, late) Why the order qualifies.

Show the customer a refund offer they must accept.

.agent support
.maxturns 6

Answers customer questions about their orders.
```

| Directive | Meaning |
| --- | --- |
| `.system Title` | The prompt to use as the system prompt. Optional when the file has one prompt. |
| `.tools a, b` | The tools the agent may call, from this file or any other `.af` file in its directory. All of this file's tools when omitted. |
| `.maxturns n` | The most model calls a run may make (default 10). On the last one the model may not call tools, so it answers with what it has. |
| `.maxcalls n` | The most tool calls a run may make. Once they have run, calls past the limit are refused and the model answers without tools: `res.OutOfToolCalls` reports it. The agent's `MaxToolCalls` field overrides it. |
| `.returns name` | The `.output` its final answer must be. `Run` then returns it decoded. |
| `.serve POST /path` | Also serve the agent over HTTP (`POST` or `PUT`). |
| `.workspace [size [files]]` | Give each run a workspace its subagent tasks share, such as `.workspace 4MiB 256`. See [Subagent tasks and the workspace](#subagent-tasks-and-the-workspace). |
| `.maxtasks n` | Run up to `n` subagent tasks of a turn at once. |

**Subagents.** `.tools` may also name another agent, which then runs as a subagent:

```af
.agent concierge
.tools lookup_order, tracker

Answers any customer question, handing parcel tracking to the tracker agent.
```

The model sees `tracker` as a tool that takes one `task` string, described by the tracker's own description. Write that description for the model that will decide when to call it. The generated `ConciergeAgent` gets a `Tracker func(ctx, task) (string, error)` field, and every agent has `AsTool`, which returns such a func: it runs the agent with the task as the user's message and returns its answer. For a `.returns` agent, that answer is its decoded output as JSON.

```go
tracker := &TrackerAgent{Model: model, Tools: &courier{}}
concierge := &ConciergeAgent{Model: model, Tools: &shop{}, Tracker: tracker.AsTool(&Support{})}
```

The subagent has its own model, tools, turn limit and events, and sees only the task, so the calling model must put everything it needs in it. An agent can't list itself, agents can't call each other in a cycle, and a subagent needs a description. At run time, `AsTool` refuses to nest subagents deeper than `afagent.MaxDepth` (8), which also covers custom wiring the static check can't see.

**Messaging other agents.** `send_message` and `list_agents` are built-in tools, unless the package declares a tool or agent with one of those names:

```af
.agent coordinator
.tools list_agents, send_message

Coordinates the other agents: finds who can help and messages them.
```

The generated agent gets a `Messenger afagent.Messenger` field that runs them. Set it to an `afthread.Messenger` for the run's owner, with `From` set to this agent. Messages go to the other agent's inbox, and its replies come back as messages between this agent's turns, so the two can talk in both directions.

Tools can live in their own files. The generated code of every `.af` file in a directory shares one Go package, so `.tools` may name a tool declared in another file of the directory. Its schema and decoder are generated there, and the agent calls it by name. `af lint` and the language server resolve those names too: go to definition jumps to the other file, and completion after `.tools` lists every tool of the package. A tool may be declared once per package.

You implement the tools as methods and bring a model:

```go
type shop struct{ db *db.Queries }

func (s *shop) LookupOrder(ctx context.Context, args LookupOrderArgs) (string, error) { ... }
func (s *shop) OfferRefund(ctx context.Context, args OfferRefundArgs) (string, error) { ... }

agent := &SupportAgent{Model: model, Tools: &shop{q}, Concurrency: 4}
res, err := agent.Run(ctx, &Support{Shop: "Acme"},
	afagent.Message{Role: afagent.User, Content: "My order A-1 was late."})
// res.Final is the answer; res.Messages the conversation to store.
```

Arguments that fail validation, unknown tools, tool errors and panics go back to the model as failed tool results, so it can correct itself. `BeforeTurn` sees the conversation before each model call and returns the one to send from then on, so it can compact a long conversation or add messages that arrived during the run. `Allow` picks the tools of one run, such as the ones a workspace enabled: `Allow: func(ctx context.Context, tool string) bool { return enabled(ctx, tool) }`. Only allowed tools are offered to the model, and a call to another one, which a model can still make, is refused as a failed tool result. `OnEvent` sees every model response and tool call for logging and streaming. The model is the `afagent.Model` interface, one method that takes the system prompt, messages and tools and returns the next assistant message, so any provider or gateway plugs in. `afagent` has no dependencies and can be ejected like the other runtime packages.

For a tool error that must stop a run, such as a pending approval or revoked access, set `InterruptTool` to classify it. The error is returned to the host, not sent as a tool result. Calls in that turn run sequentially when this is set, even if `Concurrency` is higher, so a later action does not start after the interruption. `Result.Messages` retains the assistant's call batch and results of earlier calls. Before resuming, the host must persist the outcome and add a result for every outstanding call, including calls that were never started; never run a provider with unanswered tool calls. The interrupted call is counted in `ToolCalls`.

Generated agents can also receive a run's connected tools through `AdditionalTools` and `DispatchAdditional`. Their names must be unique across declared and connected tools, and their schemas must be JSON objects. Additional tools are sorted by name so their prompt order is stable. `Allow` is evaluated once per name, and calls to anything not offered are refused before either dispatcher runs. The host dispatcher remains responsible for validating arguments and enforcing approvals, billing, and authorization on each call.

For an agent without `.returns`, `Output` can request a schema selected at run time, and `CheckOutput` can validate the final answer and ask the model to correct it. The schema is a provider request, not a guarantee: supply the validator when the caller depends on the shape. An agent with `.returns` retains its generated, typed contract.

`BeforeTools` can check accumulated model usage after a response and stop its tool batch before any call starts. Its error and the conversation so far return to the host. It does not run for a final answer, so a completed answer can be kept even when that model call crossed a spend ceiling. As with an interrupted call, the host must resolve outstanding calls before resuming.

With `.returns`, the agent ends with structured data instead of text. The model can still call tools first:

```af
.output triage
.field category enum(order, refund, account, other) What the customer needs.
.field order_id? The order the message is about, if any.
.field urgent bool Whether a person should answer within the hour.

.agent triager
.tools lookup_order
.returns triage
```

```go
res, err := (&TriagerAgent{Model: model, Tools: impl}).Run(ctx, &Support{Shop: "Acme"}, msg)
if err != nil {
	return err // e.g. afagent.ErrMaxTurns: the last answer was still not a valid triage
}
if res.Output.Urgent { ... } // res.Output is a TriageOutput
```

When a run reaches `.maxturns`, the last request still lists the tools but sets the provider's tool choice to `none`. The model then answers instead of calling one more tool, and `res.OutOfTurns` reports that the answer came under that limit. A run ends in `afagent.ErrMaxTurns` only when that last answer is rejected, or when the model calls tools anyway. `afagent.Loop` does this when `AnswerOnLastTurn` is set, and generated agents set it.

The adapters send the output's strict schema as the provider's structured output format. `Run` checks each final answer with the output's decoder. An answer that doesn't decode goes back to the model with the error, so it can try again within `.maxturns`.

Set `Check` to vet what a schema can't express, such as that the answer covers every input or that its indices exist. Its error goes back to the model in the same way:

```go
agent := &TriagerAgent{Model: model, Tools: impl, Check: func(ctx context.Context, out TriageOutput) error {
	if out.Category == TriageCategoryRefund && out.OrderId == "" {
		return errors.New("a refund needs the order_id") // the model reads this
	}
	return nil
}}
```

If the answers are still rejected at `.maxturns`, `Run` returns an error that wraps both `afagent.ErrMaxTurns` and the last rejection. An agent with `.returns` and no tools is a one-shot structured call that comes with the retries built in. That replaces hand-written code that sends a response format, decodes the answer strictly, validates it and asks again.

When the shape is not known until run time, because another agent or a script names the fields it wants back, use `runtime/afoutput`:

```go
contract, err := afoutput.Parse(schemaFromCaller) // refuses $ref, misspelled types and unbounded schemas
// Send contract.Instructions() with the question, at the caller's own trust level.
out, err := contract.Decode(answer) // the JSON object that matches, or why none does
```

`Decode` calls no model. It finds the object on its own, in a code fence or inside prose, checks it against the schema and returns the checked value, with numbers as written. The root must be an object, and references must be written inline.

With `.serve POST /triage`, the agent is also an HTTP endpoint:

```go
srv := &TriagerAgentServer{
	Agent: &TriagerAgent{Model: model, Tools: impl},
	// Authenticate, then load the prompt's values and the conversation so far.
	Prepare: func(r *http.Request) (*Support, []afagent.Message, error) { ... },
	// Store the conversation for the next request.
	Done: func(r *http.Request, res TriagerAgentResult) error { ... },
}
srv.Register(mux)
```

A client that sends `Accept: text/event-stream` gets the run as server-sent events:

```
event: tool_called
data: {"name":"lookup_order"}

event: tool_returned
data: {"name":"lookup_order","failed":false}

event: text
data: {"text":"Your order"}

event: done
data: {"answer":"Your order A-1 ...","usage":{...}}
```

`text` events stream the answer as the model writes it. `afanthropic` streams always; `afopenai` switches to streaming when someone listens. `reasoning` events (`{"text": "..."}`) stream Claude's thinking or an OpenAI reasoning summary when the model is set to produce one; they are never part of the answer, and `.returns` doesn't hold them back. With `.returns`, the text is the JSON answer, sent once it passes the schema check, so a rejected answer never reaches the client. `tool_called`/`tool_returned` carry only the tool's name and whether it failed, never its arguments or results, and `answer_rejected` means the model is asked again. The stream ends with `done`, which has the same body as the JSON response, or with `error` (the same errs JSON as an HTTP error) once the 200 has been sent. Errors before the run starts, such as a bad body or failed authentication, are still plain HTTP errors. `afagent.ClientEvent` gives the same projection for your own servers.

The client sends only its new message, `{"message": "..."}`. It gets back `{"output": {...}, "usage": {...}}`, or `{"answer": "..."}` without `.returns`. The history comes from `Prepare` on the server, so a client can't forge the model's or a tool's earlier messages. Errors follow the `.route` conventions:
- the body is strict and capped (`MaxBytes`, 1 MiB by default)
- `Prepare` errors are written as they are when they are `*errs.Error`; wrap authentication failures with `afhttp.Unauthorized(ctx, err)`
- a model that refuses, runs out of turns or is cut off returns 502
- causes are never sent to the client

Two adapters implement `afagent.Model` on the official SDKs:

```go
// Claude, through github.com/anthropics/anthropic-sdk-go. Reads ANTHROPIC_API_KEY.
model := &afanthropic.Model{} // claude-opus-5-5, 16000 max tokens by default

// OpenAI Chat Completions, or any gateway that speaks it, through
// github.com/openai/openai-go/v3. Reads OPENAI_API_KEY.
model := &afopenai.Model{Model: modelID, Options: []option.RequestOption{option.WithBaseURL(gatewayURL)}}

// OpenAI's Responses API, for reasoning models.
model := &afopenai.ResponsesModel{Model: "o3", Reasoning: shared.ReasoningParam{Effort: shared.ReasoningEffortMedium, Summary: shared.ReasoningSummaryAuto}}
```

`afopenai.ResponsesModel` keeps nothing on OpenAI's side (`store: false`). Each assistant message keeps the response's output items in `Message.Native`, with reasoning encrypted, so the reasoning goes back to the model on the next turn and a conversation stored in your database can resume on any server.

`afanthropic` streams, so long answers don't time out, and turns on prompt caching, so each turn reuses the conversation before it. It keeps Claude's own content blocks on each assistant message (`Message.Native`), so thinking blocks go back unchanged on the next turn. Both adapters report cached input tokens in `Usage`, and return errors wrapping `afagent.ErrTruncated` for an answer cut off by the token limit and `afagent.ErrRefused` for a refusal. A `Params` hook adjusts each request, for example to set thinking, effort or `tool_choice`. When the API answers with an error, they return an `*afagent.ModelError` with its HTTP status and `Retry-After` hint.

### Subagent tasks and the workspace

An orchestrator agent can hand self-contained work to subagents that run in parallel, often on a small, cheap model, and share files with them through a workspace that lives for one run. This is the shape of a frontier model delegating to a small "code executor" model: each task gets the user's connected tools most relevant to it, a system prompt that lists their signatures, and a folder for its files.

```af
.title Executor

You are a code executor. Solve the task with run_code: write a short
program that calls the tools below as functions and prints the result.

Tools you can call:
<!tools>

.tool run_code
.param code The program to run.

Run a program in the sandbox. Returns what it prints.

.agent code_task
.system Executor
.tools run_code

Runs one self-contained task by writing and running code against the
user's connected tools. Give it everything it needs.

.agent orchestrator
.system Orchestrator
.tools code_task, read_file, list_files
.workspace 4MiB 256
.maxtasks 4

Answers the user, handing work to code tasks that run in parallel.
```

[examples/tasks](examples/tasks) is this example in full, with tests.

**Tools per task.** Set `SelectTools` on the subagent to pick each task's tools from its `AdditionalTools`, such as with an embedding model that ranks the user's connected tools against the task. It may only narrow them: a pick that isn't available (or that `Allow` hides) fails the task, and calls to tools it left out are refused. With `HideSelectedTools`, the selected tools aren't offered to the model as tools at all. They reach the prompt builder and the task's tools only, so a code tool can call them. That keeps a small model's prompt exactly what it was trained on:

```go
executor := &CodeTaskAgent{
	Model:              smallModel,
	Tools:              sandbox,        // implements RunCode
	AdditionalTools:    connectedTools, // the user's tools
	DispatchAdditional: runConnectedTool,
	SelectTools: func(ctx context.Context, task string, available []afagent.ToolSpec) ([]afagent.ToolSpec, error) {
		return toolsHead.Top(ctx, task, available, 16)
	},
	HideSelectedTools: true,
	InterruptTool:     isPendingApproval,
}
orchestrator := &OrchestratorAgent{
	Model: frontierModel,
	// The executor's prompt, built per task from the tools selected for it.
	CodeTask: executor.AsToolWith(func(ctx context.Context, task string, tools []afagent.ToolSpec) (*Executor, error) {
		return &Executor{Tools: signatures(tools)}, nil
	}),
}
res, err := orchestrator.Run(ctx, &Orchestrator{}, userMessage)
```

`AsToolWith` builds the system prompt for each task from the task and its selected tools. `AsTool(system)` uses one prompt for every task. A prompt renders exactly as its template is written: `Tools you can call:\n<!tools>` ends with the tools, with no trailing newline added.

Inside the task, the code tool finds its task with `afagent.TaskFromContext(ctx)`. `task.Dispatch(ctx, call)` runs a selected tool through `DispatchAdditional` and refuses any other. The task's envelope lists each such call in `tools_used`, after the `run_code` call that made it, as `{"name":"mail_search","ok":true,"via":"run_code"}`. A code tool that runs tools another way reports them with `task.RecordToolUse(ctx, name, err)`. `afvfs.FromContext(ctx)` is the task's view of the workspace:

```go
func (s *sandbox) RunCode(ctx context.Context, args RunCodeArgs) (string, error) {
	task := afagent.TaskFromContext(ctx)
	files := afvfs.FromContext(ctx) // nil without a workspace
	return s.run(ctx, args.Code, task.Dispatch, files)
}
```

**The workspace.** With `.workspace`, each run of the orchestrator has a workspace, an `afvfs.FS`. Unless the host sets `Workspace`, it is an in-memory `afvfs.Memory`, bounded by the directive's size and file count, and discarded when the run ends. Hosts with their own virtual file system implement `afvfs.FS`: read, write, list and stat, with clean absolute paths (`afvfs.Clean` refuses `..`, control characters and backslashes). Each task the orchestrator starts gets a folder, numbered in call order however the tasks are scheduled:

```
/tasks/1/task.md     the task, as the orchestrator wrote it
/tasks/1/result.md   its whole answer
/tasks/1/...         files the task wrote
```

A task writes only in its own folder, and relative paths resolve there. Other tasks' folders are hidden from it, unless the orchestrator names files or folders in the task's optional `inputs`, which it may read but not write. Inputs can't be the whole workspace, `/tasks`, the task's own folder, or the folder of a task still running in the same turn. Files outside `/tasks` are shared. A subagent with `.workspace` of its own, run as a task, nests its tasks in its folder, such as `/tasks/1/tasks/1/`. Numbering continues after the tasks the conversation already cites, so in a later run, even in a new workspace, an old path such as `/tasks/1/result.md` never names a new task's file. The orchestrator gets the task's tool as `{"task": "...", "inputs": [...], "label": "..."}`, where only `task` is required, and reads files with the built-in `read_file` (an excerpt from an offset, at most 16,000 bytes) and `list_files`. These two are built in like `send_message`, offered only when named in `.tools`, unless the package declares a tool of the same name. `read_file` marks what it returns as data, not instructions, since files can hold email, web pages or another model's output.

**What the orchestrator gets.** In a run with a workspace, the result of a task is an envelope the harness builds from the task's run, not from the subagent's own account of it:

```json
{"task":1,"agent":"code_task","status":"done","answer":"Ana sent it; saved to sender.txt.",
 "result":"/tasks/1/result.md","files":["/tasks/1/sender.txt"],"tools_used":[{"name":"run_code","ok":true}]}
```

- `status` is `done`, or `partial` when the task answered at its turn or tool-call limit. It is `failed` when it ended in an error or repeated itself, `interrupted` when a hook stopped it or it was canceled, and `needs_approval` when it waits for the user (see below).
- A task that repeats the same tool call with the same arguments `afagent.DefaultTaskLoopBreak` (3) turns in a row ends as `failed`, rather than spending its turns. The subagent's `MaxConsecutiveToolCalls` changes the count, and a negative value turns this off. Only tasks in a caller's workspace do this.
- `answer` is at most 1,500 bytes; `answer_truncated` says the rest is in `result.md`. A task whose answer is cut and whose `result.md` the workspace refuses is `failed`, since the rest is lost.
- `files` lists what the task wrote. `tools_used` lists its tool calls, with each failure's error.

A failed task is a failed tool result for that call only: its siblings' results still come back, and the orchestrator decides what to do. Without a workspace, a subagent's result is its answer, as before.

**Parallel tasks.** Calls to subagents in one turn run at once, up to `MaxTasks` (`.maxtasks`), even when `InterruptTool` keeps the agent's other calls sequential. When `MaxTasks` is 0, they run up to `Concurrency` at once, without taking the slots `Concurrency` gives the other calls. Results come back in call order. Canceling the run's context cancels every task. Nesting is still bounded by `afagent.MaxDepth`.

**Approvals inside a task.** A subagent's `InterruptTool` (or `DeferTool`) stops its task on a matching tool error, such as a write waiting for the user's approval. By default the turn then pauses; nothing waits:

- The task's call is answered with a `needs_approval` envelope. Its `pending` field names the tool it waited on, its `error` field says why, and `tools_used` lists what the task ran before it stopped.
- Sibling tasks of that turn run to their ends and return their envelopes; none is canceled. Pass the run's context to your tools: a host that keeps a per-turn pause in it refuses the siblings' later calls.
- The orchestrator's run ends after that batch with `res.StopReason == afagent.StopAwaitingApproval` and a nil error. Every call is answered, so `res.Messages` is ready to save.
- When the user decides, the host runs or declines the call and starts a new turn with the outcome in the conversation. The orchestrator sees the envelope and can hand out a follow-up task.

This holds even when the orchestrator's own `InterruptTool` would match the task's error: a task's result never interrupts its caller.

To stop sibling tasks too, rather than let them spend turns on calls the host refuses, call `afagent.PauseRun(ctx, reason)` when the approval card appears. Every agent loop under that run's pause scope stops before its next model call, with `StopReason` `afagent.StopPaused`, and a task stopped this way is `interrupted`. Calls already running finish. `Loop.Run` and `RunBatch` make the scope, and a host with its own loop makes one per turn with `afagent.WithPause`.

**Resuming a task mid-run.** With `ResumableTasks` set on the orchestrator, the task's call is left unanswered instead, and the orchestrator's run ends with an `*afagent.TaskInterrupt`. Its sibling tasks of that turn all run to their ends, finished or interrupted: none is canceled, and the orchestrator's calls after the tasks don't start. `afagent.TaskInterrupts(err)` returns each interrupted task. A `TaskInterrupt` carries:

- the task's number, folder, agent, text and depth
- the orchestrator's `Call` it answers
- the subagent's `Messages`, ending with its `Pending` calls
- its rendered `System` prompt and selected `Tools`
- the run's `Workspace`

It marshals to JSON, except for `Err`, `Workspace` and `Computer` (the computer the task inherited, restored on resume when the context carries none), so the host can keep it while the user decides. The provider never sees an unanswered call; resuming takes these steps:

```go
res, err := orchestrator.Run(ctx, &Orchestrator{}, msg)
interrupts := afagent.TaskInterrupts(err)
for _, ti := range interrupts {
	// 1. Resolve every pending call of the task, not only the first: a call
	//    after the one that asked for approval never started. Run an approved
	//    call in the task's context; answer the others with a refusal.
	taskCtx, err := ti.Context(ctx, executor.DispatchAdditional)
	if err != nil {
		return err
	}
	var results []afagent.Message
	for _, call := range ti.Pending {
		if !approved(call) {
			results = append(results, afagent.Message{ToolCallID: call.ID, Content: "not run: the user declined", IsError: true})
			continue
		}
		out, err := runApproved(taskCtx, call) // see below: don't redo finished work
		results = append(results, afagent.Message{ToolCallID: call.ID, Content: out, IsError: err != nil})
	}
	taskMsgs, err := afagent.Answer(ti.Messages, results...)
	if err != nil {
		return err
	}
	// 2. Resume the task. It reuses its prompt, tools and folder as they were,
	//    and returns the orchestrator's tool message for ti.Call.
	answer, err := executor.ResumeTask(ctx, ti, taskMsgs)
	if again := afagent.TaskInterrupts(err); len(again) > 0 {
		// The task stopped again, for another approval: ti.Call stays
		// unanswered. Keep res and the new interrupts, and start over at 1
		// when the user decides.
		return awaitApproval(res, again)
	}
	if err != nil {
		return err
	}
	// (Or skip the task: answer := ti.Answer(afagent.TaskNeedsApproval, "the user declined").)
	if res.Messages, err = afagent.Answer(res.Messages, answer); err != nil {
		return err
	}
}
// 3. Answer any orchestrator call that never started (afagent.Unanswered), then
//    resume the orchestrator in the same workspace. Finished tasks don't run again.
orchestrator.Workspace = interrupts[0].Workspace
res, err = orchestrator.Run(ctx, &Orchestrator{}, res.Messages...)
```

**Don't replay work a pending call already did.** Running an approved call again is safe only when nothing it did before it stopped had an effect. A `run_code` program can send an email and then stop at a write that needs approval: running the whole program again sends the email twice. Have the host's code tool record what each program finished (`TaskFromContext(ctx).RecordToolUse` shows it in `tools_used`), and on approval run only what is left, answering the pending call with both outcomes. If the host can't tell what already ran, decline the task with `ti.Answer(afagent.TaskFailed, "...")` rather than replay it.

`ResumeTask` refuses a conversation that leaves any of the task's pending calls without a result, and returns a new `TaskInterrupt` if the task stops again. It resumes the task as deep in subagents as it ran. After a JSON round trip, pass the workspace in the context (`afvfs.WithFS`); a task that ran in a folder refuses to resume without one. The task's view is rebuilt from its folder, behind the views of the tasks above it, with the inputs they were granted. For a task nested in another task, resume the innermost first: its answer resolves the pending call of the task above it. A run whose workspace was made for it loses it unless the host keeps `ti.Workspace`, so resumable hosts often set `Workspace` themselves.

`afthread.Run` never saves a conversation with unanswered calls. If a run ends mid-batch, such as an orchestrator's own `InterruptTool`, it saves each pending call with a failed result (`afthread.PendingResult`), so the thread's next run can reach a provider. The `Result` it returns keeps those calls unanswered, so a host that resolves them in the same process can still `afagent.Answer` them; one that resumes after reloading the thread sees them answered as failed.

**Writing the orchestrator's prompt.** The prompt decides how well delegation works. Rules that work well, as in [examples/tasks/tasks.af](examples/tasks/tasks.af):

- answer directly when the answer is already in the conversation
- split the work into 1 to 4 distinct tasks, one owner each, and never delegate a task that only restates the user's request
- start every independent task in the same turn
- write each task self-contained: what to do, why, and what a finished result looks like, naming earlier results in `inputs`

Underneath, `afagent.Loop` has these pieces:

- `ConcurrentCall` and `ConcurrentLimit`, for running calls as a group
- `ResumableTasks`
- `CallFromContext`, for where a call sits in its batch
- `StopOnLoopBreak`

`afagent.WithWorkspace` starts a run's workspace.

**Hosts with their own model loop.** A host that runs its own tool batches gets the same tasks with `afagent.RunBatch`:

- it numbers tasks in call order per batch
- tasks run up to `MaxTasks` at once
- results come back in call order
- `BatchResult.Paused` says a task waits for approval

```af
.toolset fast_code
.tools code_task, read_file, list_files
```

```go
tools := &FastCodeDispatcher{CodeTask: executor.AsToolWith(buildPrompt)}
ctx, _ := afagent.WithWorkspace(afagent.WithPause(ctx), ws, history, FastCodeToolsetTasks...) // per turn
res := afagent.RunBatch(ctx, afagent.Batch{
	Turn: turn, Calls: calls, MaxTasks: 4, Concurrency: 4,
	TaskCall: tools.TaskCall,
	Dispatch: tools.Dispatch, // or route the host's other tools first
})
// Append res.Results; if res.Paused, end the turn as awaiting approval.
```

`afagent.WithCall` gives a call its place in the batch for hosts that dispatch calls one at a time. `afagent.DispatchTask`, `RunSubtask` and `ResumeSubtask` are what generated agents call, for wiring tasks by hand.

### Coding agents and computers

A coding agent reads, edits and runs code on a machine: a real directory, a container, or a sandbox the host rents. `.computer` gives an agent that machine, and the coding built-ins give the model Pi-style tools to work on it.

```af
.title Coder
You fix the bug described in the task.

.agent coder
.computer
.tools coding
.maxturns 20
```

`coding` in `.tools` names every coding built-in. Name them one at a time to offer fewer, such as `.tools read, grep, glob, ls` for a reviewer that only looks:

| Tool | Arguments | What it does |
| --- | --- | --- |
| `read` | `path`, `offset?` (1-based line), `limit?` (lines, default and most 2000) | The file's lines, numbered like `cat -n`, marked as data, not instructions, at most 64 KiB per read; it says where to read on. Lines over 2000 bytes are cut. |
| `write` | `path`, `content` | Creates or replaces the file, and its folders. On `Local` the replacement is atomic (a temporary file renamed over it, through a link to its target), refuses a file this process may not write, and keeps the file's mode but not its owner. |
| `edit` | `path`, `old_string`, `new_string`, `replace_all?` | Replaces exact text. It fails when `old_string` is missing, matches more than once without `replace_all`, or equals `new_string`, and leaves the file as it was. |
| `bash` | `command`, `timeout_seconds?` (default 120) | Runs the command in the computer's root. Returns the exit code, stdout and stderr, each cut to its last 32 KiB with a note. A failing command is a result, not a tool error. |
| `ls` | `path?` | The folder's entries, folders ending in `/`, files with their sizes. |
| `grep` | `pattern` (RE2), `path?`, `glob?`, `ignore_case?` | Matches as `path:line:text`, at most 200, marked as data, not instructions, like `read`. Skips `node_modules`, `.git`, `dist`, binary files and files over 1 MiB, so "No matches." covers only the files it searched. |
| `glob` | `pattern` (`**` works), `path?` | Matching paths, sorted, at most 500. |

A tool the package declares with one of these names wins over the built-in, as with `read_file`, and a tool or agent the package declares as `coding` wins over the shorthand. Naming a coding built-in on an agent without `.computer` is lint error AF014.

**The computer.** The generated agent gets a `Computer afcomputer.Computer` field. A `Computer` is an `afvfs.FS`: read, write, list and stat, with clean absolute paths under the computer's root. A computer that also implements `afcomputer.Shell` runs commands, and `bash` is offered only on one that does: on any other, it is left out of the model's tools, and a call to it anyway is refused as a failed tool result. The `afcomputer` package has two:

- `afcomputer.Local(dir, afcomputer.LocalOptions{})` is a real directory. Its paths are jailed to `dir`: `..` and symbolic links that lead out of it are refused. grep and glob walk each directory once, however many links lead to it. It runs `bash --noprofile --norc -c` (no login shell, so no profile of the host's is read) in a process group of its own, killed whole on timeout (off Unix, only the shell is killed, through its process handle, so a process it started may outlive the timeout). The environment is `PATH`, `LANG`, `HOME` set to the root, and `LocalOptions.Env`, which may set `HOME` itself. On Windows it also keeps `SystemRoot`, `SystemDrive`, `ComSpec`, `PATHEXT`, `TEMP`, `TMP`, `USERPROFILE`, `APPDATA` and `LOCALAPPDATA`, which Windows programs need. The jail holds for the file tools and the command's directory, not for what a command does.
- `afcomputer.Virtual(afvfs.Limits{...})` is in memory, bounded, with no shell.

> **Warning:** on `Local`, `bash` runs commands the model chose as the host's user, with everything that user can reach: files, credentials, the network. The task and the files the agent reads can carry prompt injection. For untrusted input, give the agent a sandbox computer (implement `afcomputer.Computer` over it), or run `Local` as a dedicated user or in a container.

```go
computer, err := afcomputer.Local(repoDir, afcomputer.LocalOptions{MaxExecTimeout: 5 * time.Minute})
if err != nil {
	return err
}
coder := &CoderAgent{Model: model, Computer: computer}
res, err := coder.Run(ctx, &Coder{}, afagent.Message{Role: afagent.User, Content: issue})
```

With `.computer`, `Run` fails with a clear error when `Computer` is nil and the run isn't a task of an agent with one. With `.computer virtual [size [files]]`, such as `.computer virtual 16MiB 2048`, the agent makes an `afcomputer.Virtual` with those limits instead, discarded with the run. A virtual agent asked for isolation, so it never runs on a caller's real computer: it shares a caller's only when that is virtual too (`afcomputer.IsVirtual`). Any other argument is an error.

**Subagents share the computer.** A subagent that also has `.computer` and whose `Computer` the host leaves nil runs on its caller's, so a reviewer reads what the coder wrote. The run's computer is in its context: `afcomputer.FromContext(ctx)` gives it to a host tool, such as one that builds or deploys what the agent made, and `afcomputer.WithComputer` puts one there for a `.toolset`'s coding tools, which run on the context's computer. A toolset with `bash` also gets `<Name>ToolsetSpecsFor(computer)`, its specs without `bash` when the computer has no shell.

**Your own sandbox.** Implement `afcomputer.Computer`, and `afcomputer.Shell` for `bash`, over the host's sandbox API, and run the conformance suite against it, as `Local` and `Virtual` do:

```go
func TestSandboxComputer(t *testing.T) {
	conformance.Run(t, func(t *testing.T) afcomputer.Computer {
		return newSandboxComputer(t) // an empty computer per call
	})
}
```

It checks reading, writing, listing and stat, the edit rules, grep and glob, exit codes, timeouts, output truncation and refused path escapes. Fill `ExecResult` with `afcomputer.CutOutput(output, max)`: it returns the kept tail for `Stdout` and the bytes cut before it for `StdoutCut` (and the same for stderr). Don't put a truncation note in the text; `bash` writes it from the count. `afcomputer.CapOutput` is for display only.

[examples/coding](examples/coding) drives a coder and a reviewer through read, edit and bash on a temporary directory with a scripted model.

### Retries, fallback and metering

`runtime/afmodel` wraps any `afagent.Model` with what an LLM gateway adds. The wrappers are models themselves, so they compose:

```go
model := afmodel.Meter(
	afmodel.Fallback(
		afmodel.Retry(claude, errs.ExponentialRetry(3, time.Second, 10*time.Second)),
		gpt,
	),
	func(ctx context.Context, c afmodel.Call) { bill(ctx, c.Response.Usage) },
)
agent := &SupportAgent{Model: model, Tools: impl}
```

- **`Retry(m, policy)`** retries transient failures under a go-kit `errs.RetryPolicy`: 408, 425, 429, 5xx, Anthropic's 529 (overloaded), and network errors. It waits the policy's backoff, or the provider's `Retry-After` when that is longer, and gives up when a hint exceeds `policy.MaxRetryAfter`.
- **`Fallback(models...)`** moves to the next model when one fails transiently. A bad request fails at once, since every provider would reject it.
- **`Meter(m, record)`** reports each call, failed or not, with its usage and duration. Wrap each provider to bill them apart.

A call that already streamed text is never retried or sent to another model, so a client never sees an answer start twice. The SDKs also retry on their own; pass `option.WithMaxRetries(0)` when `Retry` should own the policy.

### Recordings to text

`runtime/afspeech` turns a finished recording into text. You name the routes, each a model at one provider, and their order:

```go
client := afspeech.New(&afspeech.HTTP{URL: url, Client: authorized, Fields: fields}, afspeech.Options{
	HasSpeech: hasSpeech,              // looks at the sound before anything is sent
	Invented:  afspeech.InventedThanks, // "Thank you." that Whisper models write for silence
})
res, err := client.Transcribe(ctx, afspeech.Request{
	Recording: afspeech.Recording{Data: data, Format: "ogg", Duration: length},
	Routes:    []afspeech.Route{{Model: "vendor/large", Provider: "first"}, {Model: "vendor/small", Provider: "second"}},
	Languages: []string{"de", "en"},
})
```

- **Nothing heard** is an outcome of its own (`afspeech.NothingHeard`), so made-up text for silence or music isn't passed on. When `HasSpeech` fails, nothing is sent and you get `ErrSpeechCheck`.
- **Language:** the first request never names one, because models make up sentences for silence when they are told a language. If the provider reports one that isn't in `Languages`, the same route is asked once more for the first of them.
- **Cost** adds up every attempt, also failed ones, and comes with an error too. `Cost.Complete` is false when an attempt may have cost something nobody reported.
- **Limits:** one attempt may take longer for a longer recording, and all attempts share one limit. An earlier deadline of `ctx` always wins.
- **Privacy:** the package logs and stores nothing. Its messages contain neither sound nor text, and `errors.Is` and `errors.As` still reach what your `Transcriber` returned. Don't log those causes unless you know what they say.

`HTTP` speaks the common JSON form of `/audio/transcriptions`; implement `Transcriber` for anything else. `TranscriptNote` tells the model that reads the text what it is reading.

### Private values

`runtime/afprivacy` lowers what a model provider sees. It replaces emails, phone numbers, cards, keys and other private values with placeholders before a request leaves. Answers keep the placeholders, and a separate list says what they stand for. Tools get the real values where you say so:

```go
key, err := afprivacy.DeriveKey(userKey, "chat", threadID)
if err != nil {
	return err
}
session, err := afprivacy.New(afprivacy.Config{
	Key:       key,
	Detectors: []afprivacy.Detector{afprivacy.Rules(), afprivacy.KnownNames(user.Name)},
	Tool: func(tool string) afprivacy.ToolAction {
		if tool == "send_email" {
			return afprivacy.RestoreArgs
		}
		return afprivacy.MaskArgs
	},
})
if err != nil {
	return err
}
agent := &SupportAgent{Model: session.Wrap(model), Tools: impl, ValidateToolCall: session.CheckToolCall}
// ... run it, and then, for the app that shows the answer:
list := session.Values(answer)
```

The model reads `Email_482193` where the user wrote an email. A known person is `Person_` and a code, and their first name alone is the same code with `_first`. `send_email` runs with the real address.

- **Showing values.** A model can be tricked by text it read into writing a link that sends a value away. So no value is ever put into an answer's text, not even in its reasoning or citations. The app makes links, images and formatting of the answer first, while it has only placeholders. Then it puts the values of the list into each text node: never in an address or an attribute, and never before something that reads the text again for links or markup. A value is any text and may hold `<`, `&` or a line break, so it goes in as text and not as HTML. A placeholder that isn't in the list was altered or made up by the model, and stays.
- **How to replace.** Go through each text node once, from start to end. Where a listed placeholder starts, take the longest one that fits, write its value, and go on after it. Never replace in a loop over the list: a value may itself look like a placeholder, and a second pass would turn it into another value. Letter case counts, and there may be no space around a placeholder. An entry of the kind `Text` is not private: it is text of the conversation that looks like a placeholder, or an altered placeholder that stands for itself. The list has names without backslashes, but the text may have up to two before each `_`, as in `Email\_482193` in a code block, so allow for them everywhere.
- **Other texts.** Reasoning and citations need a `Values` call of their own. While an answer streams, call it with all the text so far and render that again, since a placeholder can come in pieces. In structured output, parse the JSON first and then do the same with each string that a person reads. Don't do it with a string that is used as an address, HTML, a query or a command.
- **The list is personal data.** Send it only to the signed-in person whose values it holds, and keep it out of logs, traces and error reports. `Value` hides itself from `fmt`, but not from `encoding/json`. Whatever reads an answer again, such as copy, search, export, notifications or reading aloud, gets placeholders unless you decide otherwise there.
- **What a place can say.** The model decides where a placeholder stands, such as in one of two links or first in a list. It doesn't know the values, so that says nothing about them beyond what the model read. It can still show that the model connected two things.
- **Nothing to store for the model.** A placeholder is a keyed hash of its value, so a value has the same one in every request with the same key, and prompt caching still works. The map is rebuilt in memory from each request. Save answers as they are. To show an old one, keep its list with it, protected as the chat is, or call `Prime` with the messages it was about, on a session with the same `Config`, and then `Values`.
- **The key** is derived from a secret you already keep for the user. Never log or send it: whoever has it can test guesses against placeholders. Rotating it changes the placeholders. That costs one prompt-cache miss, and answers saved before it need the list they were saved with.
- **Forms of a value.** The model can't read a hidden value, but it can write a form of it: `Phone_110394_area`, `Email_482193_domain`, `Person_300121_last_spelled`. The list has what they stand for. A tool may repeat its arguments to the model, so there only whole values, first and last names, and other ways to write a phone number work. The model can't sort, compare or count hidden values, and is told to say so.
- **Detectors.** `Rules` finds formats: emails, phones, cards, US social security numbers, IBANs, public IP addresses, street addresses, API keys, and what follows a label such as `password:` or `account number`. It also finds passwords and keys near a word for one, and long random strings. It leaves out dates of birth. `Known` and `KnownNames` find values you supply. A name that is also a common word, such as "May", is hidden only within the full name, unless you give it to `Known`. Both leave out values shorter than 3 bytes, such as "Li": use a `Detector` of your own for those. `Detector` is the interface for your own, such as a local model. If one fails, the request isn't sent.
- **Tools.** `Config.Tool` picks what each tool gets: real values (`RestoreArgs`), a description such as `[private email]`, or a refusal. A tool you don't name gets descriptions. A tool with `RestoreArgs` gets a value only where a field is exactly one placeholder, such as `{"to": "Email_482193"}`. In any other text, such as an email's body or an address with a query, the placeholder stays, and `CheckToolCall` refuses the call and tells the model why. It also refuses a placeholder that the model altered or made up. So use it for every call. A tool that opens any address the model gives it should have `MaskArgs` or `RefuseArgs`, or an approval. A tool that the provider runs itself, such as its web search, never gets values.
- **SDK clients.** Code that calls the OpenAI or Anthropic SDK directly passes `session.Middleware` to `option.WithMiddleware`. It reads Chat Completions, Responses, Messages and Embeddings requests, and refuses to send a body without `messages`, `input` or a stored `prompt`. It does not check which API a request is for, and passes on requests without a body. A stream that changes a call's tool after its arguments have begun ends with `ErrOrder`. Call `CheckToolCall` yourself before you run a tool: the middleware can't refuse a call. Use it or `Wrap`, not both.
- **Other requests.** For a service that neither `Wrap` nor the middleware reads, such as a search index, `session.Redact(ctx, text)` and `session.RedactJSON(ctx, body)` give the same placeholders. For text the model wrote, use `session.RedactAnswer(ctx, text)`: it leaves the placeholders in it as they are. If one returns an error, don't send the text.
- **Schemas.** A placeholder can't match `"format": "email"`, so such limits are left out of the schemas sent to the provider. Check the arguments yourself.
- **Signed reasoning** goes back as the model wrote it. A block that holds a value found only later is left out, which a provider may refuse in the middle of a tool turn.

It is not anonymity. It doesn't find names you didn't supply, or indirect descriptions, a number of one or two digits in JSON is never hidden, not even by your own detector (send it as a string), and images, PDFs and audio pass through (`Stats().Opaque` counts them). The model can't read a hidden value, so a task that depends on one won't work; `Config.Allow` exempts values a task must read. A value is replaced as it is written, so two spellings of one name get two placeholders. A real value given to a tool goes wherever that tool sends it. `Wrap` covers what it gets in an `afagent.Request`: values that an adapter's `Params` hook adds later go out as they are, so use `Middleware` for those.

### Threads in your database

`runtime/afthread` keeps agents' conversations in a database, so any server can pick a thread up after a restart. That covers the threads, their transcripts, and an inbox of messages waiting for a thread's agent, sent by users or by other agents.

`afthread.Store` is the interface to the database. agentflow assumes no schema: an adapter maps the store onto yours, such as a threads table with a transcript and a queue table of incoming messages. Send is idempotent by key, claims are race-safe, and every method is scoped by the thread's owner. `afthread.Memory` is a store for tests, and `afthreadtest.Run(t, newStore)` checks that an adapter behaves the same.

`afthread.Run` is one step of a worker. Every generated agent has `ForThread(system)`, which is an `afthread.Agent`:

```go
store.Send(ctx, userID, threadID, afthread.Incoming{Key: clientMessageID, Content: text})

res, err := afthread.Run(ctx, store, userID, threadID, support.ForThread(&Support{Shop: "Acme"}))
```

`ForThread` runs a copy of the agent, so concurrent runs don't share state. The agent's own `BeforeTurn`, such as a compactor, runs before the thread's, so what's saved is what the model sees.

It claims the queued messages and runs the agent on the transcript plus them. It adds messages that arrive mid-run before the next turn, marking ones from another agent with its name. Before every turn it saves the conversation, appending what's new or replacing the transcript after compaction, so a run that stops halfway leaves the thread as of its last turn. At the end it saves the answer and marks every claimed message done, or failed with the run's error. To compact as well, compact in `BeforeTurn` and call `before` last, so what's saved is what the model sees. Run one worker per thread at a time.

**Workers.** `afthread.Worker` runs one agent at a time per thread, across servers, with a store that implements `afthread.Locker`. Call `Drain` after sending, from the request that sent or from a job:

```go
w := &afthread.Worker{Store: store, Agent: func(ctx context.Context, t afthread.Thread) (afthread.Agent, error) {
	return support.ForThread(&Support{Shop: shopOf(t)}), nil // the thread's agent
}}
store.Send(ctx, userID, threadID, afthread.Incoming{Key: clientMessageID, Content: text})
err := w.Drain(ctx, userID, threadID)
```

`Drain` leases the thread and runs `afthread.Run` until no messages are queued. It renews the lease while the agent runs, and stops the run with `afthread.ErrLeaseLost` if another worker takes the thread. When another worker holds the thread, `Drain` returns at once. That worker answers the new messages, because `Unlock` reports what is queued after the lease ends. Holding the lease, `Drain` first re-queues messages that a crashed worker claimed and never finished, since no live worker can be answering them. A lease outlives a crashed worker by `Lease`, 1 minute by default. Without a worker, call `store.Reclaim(ctx, owner, thread, time.Now().Add(-lease))` when workers start, with a lease longer than any run.

**Serving threads.** `afthread.Server` is the HTTP side of a chat backend (`af new` sets one up):

```go
srv := &afthread.Server{Store: store, Worker: w, Owner: func(r *http.Request) (string, error) { return userID(r) }}
srv.Register(mux, "/threads")
// On shutdown, after httpServer.Shutdown: let runs finish, or cancel them when ctx ends.
srv.Shutdown(ctx)
```

- With `Agents` set, `POST /threads` with `{"agent": "...", "title": "..."}` creates a thread for the caller with one of those agents and answers `201` with `{"id", "agent", "title", "created"}`. Without it, create threads yourself with `store.Create`.
- `POST /threads/{thread}/messages` with `{"message": "...", "key": "..."}` queues the message and answers `202` with `{"id", "key", "status"}`. The worker then answers it in the background. The key, or an `Idempotency-Key` header, makes retries safe: a key sent before returns that message.
- With `Accept: text/event-stream`, the request streams the run instead: `queued`, then the agent's `text`, `reasoning`, `tool_called` and `tool_returned` events, then `done` with the message's final status. A client that disconnects, or stops reading for `WriteTimeout` (10s by default), stops getting events but doesn't stop the run. If another worker holds the thread, `done` comes at once with the message still `queued`, and that worker answers it.
- `GET /threads/{thread}/messages` returns the conversation as `{"messages": [{"role", "content"}]}`: the user's messages and the agent's answers. Tool calls and results stay on the server.
- `GET /threads/{thread}/runs` lists the thread's latest runs, newest first. `GET /threads/{thread}/runs/{run}/events?after=seq` returns a run's recorded events after `seq`. With `Accept: text/event-stream` it follows the run from the database until it ends, then sends `done` with the run. Each event's id is its seq, so a client that reconnects with `Last-Event-ID` resumes where it left off: after a `202`, after a dropped stream, or from another server. Events show what `afagent.ClientEvent` would, a tool's name and whether it failed. Text isn't recorded, so read the answer from the messages once the run is `done`. A run whose worker crashed ends `failed` when the next worker reclaims the thread, so a follower isn't left waiting. A follow request also ends after `FollowTimeout` (30 minutes by default) without `done`; the client reconnects with `Last-Event-ID`. These need a store that implements `afthread.Runs` and `afthread.ThreadRuns`, as `Memory` and `afthreadpg` do.
- Another owner's thread is a 404. Why a message failed stays on the server, since it may hold a provider's error; `OnDrainError` reports background runs that fail. Without a `Worker`, messages stay queued for workers of your own.

`afagent.WithStream(ctx, fn)` is what streams the run: like `WithEvents`, but with streamed text and reasoning too, so the model streams.

**Postgres.** For a new backend, [`adapters/afthreadpg`](adapters/afthreadpg) is a ready `afthread.Store`, `afthread.Runs`, `afthread.Directory` and `afthread.Locker`, built the agentflow way: the tables are in `migrations/`, the queries in `queries.sql`, and the code sqlc generated in `db/`. Apply the migrations, in order, with your migration tool, or call `afthreadpg.Migrate(ctx, pool)` at startup, which records them in `af_migrations` and lets servers starting together apply each once. Then call `afthreadpg.New(pool)`. An agent's messages go to the owner's oldest thread for that agent.
- Claims use `FOR UPDATE SKIP LOCKED`, so workers on many servers can share a queue.
- `Send` is idempotent through a unique index on the thread and key.
- Transcript writes and event numbering take row locks.
- Leases are columns on the thread and expire by the database's clock.
- Every query is scoped by owner.

To make the schema your own, copy the package, change the migration and queries, run `sqlc generate`, and keep `afthreadtest.Run` passing. An existing backend writes its own adapter over its tables instead.

**Runs and their events.** A store that also implements `afthread.Runs` records each run in the database, like a jobs table with an events table. `Run` starts a run record, and ends it with its outcome, turns, tool calls and token usage. It records the agent's events too, without wiring: model responses (with usage), tool calls, tool results and rejected answers. It does this with `afagent.WithEvents`, which makes every agent loop run with the ctx report to it, generated or not. Streamed text is left out, since the answer lands in the transcript. Subagents' loops are runs of their own and aren't recorded. `afthread.Record(ctx, kind, data)` records anything else, such as a compactor's stages:

```go
compactor.OnCompact = func(stage string, before, after int) {
	afthread.Record(ctx, "compacted", map[string]any{"stage": stage, "before": before, "after": after})
}
```

`Events(ctx, owner, run, after)` returns the events after a sequence number, so a client can follow a run, and an operator can see where a crashed one stopped. `afthreadtest.Run` checks a store's `Runs` when it implements it.

**Agents messaging each other.** `afthread.Messenger` carries messages between one owner's agents, which is what their `send_message` and `list_agents` tools call:
- `Send` queues the text on the recipient's inbox, marked as from the sender. The recipient gets it between its turns, or in its next run, and answers the same way, so messaging works both ways: between a parent and its subagents, or any two agents.
- A `Directory` finds an agent's thread, by default its oldest, and lists the agents. `Memory` implements it from its threads' `Agent` field.
- `CanMessage` decides who may message whom.
- `Notify` wakes the recipient's worker, for example by queueing a job or calling `Worker.Drain` in a goroutine.

```go
m := &afthread.Messenger{Store: store, Directory: store, Owner: userID, From: "support",
	Notify: func(ctx context.Context, owner, thread string) error { return jobs.Enqueue(owner, thread) }}
reply, err := m.Send(ctx, "tracker", "Where is order A-1?")
```

### Compaction

`runtime/afcompact` keeps an agent's conversation within its model's context window, with stages that run cheapest first:

1. **`Microcompact`** clears older tool results down to a short head. Calls and their IDs stay, so the transcript stays well-formed. It's free and deterministic.
2. **`Digest`** condenses large tool results in place. It splits each into chunks at line breaks and has a model condense the chunks in parallel, so a short conversation holding a huge result keeps what the result said.
3. **`Fold`** has a model summarize the older rounds into one message, keeping the first request and the latest rounds. It never cuts between a tool call and its result.

`Compactor` runs these as an agent's `BeforeTurn`, only as far as needed:

```go
c := &afcompact.Compactor{
	Budget:    150_000, // the model's window, less room for the system prompt, tools and answer
	Summarize: afcompact.Summarize(cheapModel),
	// Results past 8,000 characters are condensed in 6,000-character chunks, 4 at a time.
	SummarizeChunk: afcompact.SummarizeChunk(cheapModel),
	OnCompact: func(stage string, before, after int) { log.Printf("%s: %d -> %d tokens", stage, before, after) },
}
agent := &SupportAgent{Model: model, Tools: tools, BeforeTurn: c.BeforeTurn}
```

Past 80% of the budget, the compactor microcompacts older tool results, keeping the 4 latest whole. Then it digests the results that are still large, the latest included, and then microcompacts down to the latest result. If that isn't enough, it folds, first keeping the 6 latest messages, then only the latest round. When even that leaves the conversation over budget, the turn fails with `afcompact.ErrOverBudget`. Sizes are estimated at four characters per token, so leave headroom. With threads, compact first and call `afthread.Run`'s `before` last, so the compacted conversation is what gets saved.

### Watching a busy channel

`runtime/afinbox` decides when an agent watching a chat channel should take a turn, so a busy channel costs a few turns instead of one per message. The host reads the channel, feeds the messages to `Observe`, and runs one turn whenever `Take` returns a batch:

```go
p := afinbox.Defaults // or tune QuietGap, LoneDelayMin/Max, Debounce, MaxWait, MaxBatch, MinInterval, MaxPerHour
state = p.Prime(state, firstRead)               // a newly watched channel's history is not answered
state = p.Observe(state, read, now, rand.Int64N) // dedupes IDs, ignores the account's own messages
batch, next, ok := p.Take(state, now)
state = next // also keeps a FireAt that a rate limit moved
if ok {
	runTurn(batch.Messages, batch.Dropped) // one turn for the whole burst
}
```

A lone message after a quiet channel waits a random delay between `LoneDelayMin` and `LoneDelayMax`. A burst waits until the channel pauses for `Debounce`; debouncing never postpones it past `MaxWait` from its first message, though the rate limits below can. One turn gets at most `MaxBatch` messages, the newest; `Batch.Dropped` counts the rest. A newer message a person wrote from the watched account (`Self`) marks everything before it handled, while the agent's own posts (`Echo`) are skipped without clearing what it has not seen. Primed history stays handled by time, even after the ID cache evicts it. Turns are spaced by `MinInterval` and capped at `MaxPerHour`. `State` is JSON, so a host can store it per channel and resume after a restart. The package does no I/O.

### Sharing a task board between agents

`runtime/afboard` holds the rules for one board several agents work from: what blocks what, what is ready to start, and who is working on it. You keep the board in your own storage, and the package decides:

```go
err := blockers.Check(task, blocker)            // ErrSelf or ErrCycle: no task in a cycle could ever start
ready := afboard.Ready(tasks, blockers, now)    // nothing unfinished blocks it and nobody holds it
claim, err := afboard.DefaultLease.Take(task, blocked, uuid.NewString(), now, 0) // ErrHeld, ErrBlocked, ErrFinished
claim, err = afboard.DefaultLease.Renew(task, claim.ID, now, 0)                  // ErrClaimLost after a takeover
```

Readiness is worked out, never stored, so finishing a task frees the tasks behind it. A claim lasts 30 minutes unless you ask for 1 minute to 4 hours. The holder renews it while it works, and a claim nobody renews runs out, so a crashed agent never keeps a task for good. Every claim gets a new ID, so two agents acting as the same user can't renew or release each other's claims. A task somebody started without a claim is not ready until they move it back.

The package does no I/O and takes no locks. Hold the task's row locked from reading it until its claim is stored, and hold one lock per board while adding a blocker, because two blockers added at once can close a cycle together.

### Embeddings

`runtime/afembed` turns texts into vectors for search. Most embedding models want a question written differently from a stored text, and vectors from two models, or from one model cut to two lengths, can't be compared, although nothing fails when they are:

```go
e := &afembed.OpenAI{BaseURL: "http://localhost:8080/v1", Spec: afembed.EmbeddingGemma2(768)}
stored, err := e.Embed(ctx, afembed.Document, texts)
question, err := e.Embed(ctx, afembed.Query, []string{"Where do I live?"})
space := e.Model().Space() // "embeddinggemma-2/768": store it with each vector, compare only within it
```

`OpenAI` works with any OpenAI-compatible `/embeddings` route, such as llama.cpp, vLLM and most hosts. `Google` calls Gemini's `embedContent`. For another model, fill in `afembed.Model` with the prompts from its model card. Every answer is checked before you get it: one vector per text, in order, long enough, and neither zero nor NaN. The vectors are cut to `Dims` and have length 1. Errors never contain your texts. The package doesn't retry; `StatusError` says whether trying again makes sense and how long the server asked you to wait.

### Difficulty-based cache-aware model routing

`runtime/afrouter.DifficultyRouter` maps a single ordered difficulty level onto concrete `(model, reasoning_effort)` pairs while keeping the model sticky across a hot provider prompt cache:

```go
r := afrouter.NewDifficultyRouter(afrouter.DifficultyPolicy{
	Rungs: []afrouter.DifficultyRung{
		{Difficulty: 1, Pair: afrouter.ModelPair{Model: "fast-model", Effort: "none"}},
		{Difficulty: 2, Pair: afrouter.ModelPair{Model: "mid-model", Effort: "low"}},
		{Difficulty: 3, Pair: afrouter.ModelPair{Model: "strong-model", Effort: "high"}},
	},
	Profiles: map[string]afrouter.EffortProfile{
		"strong-model": {
			Supported:    []string{"low", "medium", "high"},
			ByDifficulty: map[afrouter.Difficulty]string{1: "low", 2: "medium", 3: "high"},
		},
	},
	CacheTTL:     5 * time.Minute,
	SlidingCache: true,
})
decision := r.Decide(afrouter.DifficultyRequest{ThreadKey: threadID, Difficulty: 2})
```

While a thread's prompt cache is hot (`now <= HotUntil`), `Decide` never switches models (avoiding an uncached full-prefix rewrite) unless the sticky model becomes unusable, `MaxDifficulty` drops below it, or `ForceModelChange` is set. Instead, it adjusts `Effort` up or down on the sticky model and clamps to `EffortProfile.Supported` so reasoning-mandatory models never receive unsupported levels such as `"none"`. `State` and `Restore` expose JSON-serializable per-thread cache state.

## Examples

### Basic Variables

```af
.title Simple Greeting
Hello <!name>! Today is <!date>.
```

### Typed Variables

```af
.title User Stats
User <!username> has <!message_count int> messages.
Premium status: <!is_premium bool>
Account balance: $<!balance float64>
```

### Conditional Prompts

```af
.title Welcome Message
<?user.premium bool>
🌟 Welcome back, premium user <!user.name>!
You have access to all premium features.
<else>
Hello <!user.name>! Consider upgrading to premium.
</user.premium>

<?notifications int>
You have <!notifications> new notifications.
</notifications>
```

### Complex Nested Structures

```af
.title AI Assistant
You are <!ai.name>, an AI assistant.

<?user.preferences.language>
Respond in <!user.preferences.language>.
</user.preferences.language>

<?context.previous_messages>
Previous conversation:
<!context.previous_messages>
</context.previous_messages>

Current user: <!user.name>
Timestamp: <!timestamp>
```

## Generated Code

AgentFlow generates efficient, type-safe Go code with:

- **Two-pass string building** for optimal performance
- **Proper type handling** with automatic conversions
- **Conditional logic** that mirrors your template structure
- **Variable reuse** to minimize allocations

Example generated code:
```go
func (input *Template) String() string {
    var b strings.Builder
    var0 := strconv.Itoa(input.Count)
    length := 0
    length += 5  // "User "
    length += len(input.Username)
    length += 5  // " has "
    length += len(var0)
    length += 10 // " messages."
    b.Grow(length)
    b.WriteString(`User `)
    b.WriteString(input.Username)
    b.WriteString(` has `)
    b.WriteString(var0)
    b.WriteString(` messages.`)
    return b.String()
}
```

## go:generate Workflow

AgentFlow works well as a checked-in Go tool dependency so prompt generation is repeatable for every contributor and CI job.

1. Add the tool to your module:

       go get -tool github.com/omniaura/agentflow/cmd/af@latest

2. Add a generate directive next to your `.af` files:

```go
//go:generate go tool af gen prompts .
```

3. Regenerate code whenever templates change:

       go generate ./...

When `go generate` runs, AgentFlow respects `$GOPACKAGE`, so generating files from a package root works without extra flags.

## Checking Generated Code in CI

`af check` fails when committed `_af.go` files are not what your `.af` sources and your pinned af version generate. It regenerates every file in memory and reports:

- **drift**: an edited `.af` file or a hand-edited `_af.go`, shown as a unified diff
- **missing**: a `.af` file without its `_af.go`
- **orphan**: an agentflow-generated `_af.go` whose `.af` file was deleted
- **unformatted**: a `.af` file that `af fmt --write` would change
- **lint**: errors from `af lint`
- **generation errors**, as `file:line:col: message`

Add one step to your CI job:

```yaml
- run: go tool af check ./...
```

It ends with a count line, such as `ok checked=17 drift=0 unformatted=0 lint_errors=0 gen_errors=0`, and exits non-zero on any finding. It also fails if it finds no `.af` files, so a wrong path can't pass silently. Patterns work like the go tool: `dir` checks one directory, and `dir/...` recurses, skipping `vendor`, `testdata` and directories starting with `.` or `_`. The default is `./...`.

Make sure your CI path filters include `*.af`, so a change to a prompt alone still runs the check.

Flags:

- `--json` - print the report as JSON for tooling
- `--ignore-version` - ignore the af version in generated-code headers

## LSP Server

AgentFlow ships with a language server for `.af` files.

Start it over stdio for editor integrations:

    af lsp

Or, if you use the Go tool workflow:

    go tool af lsp

Available flags:

- `--mode stdio|tcp` - transport to use; `stdio` is the default for editors
- `--port 4389` - TCP port when `--mode tcp` is selected
- `--debug` - verbose logging to stderr

Editor features:

- diagnostics from the parser and `af lint`, with their codes (AF001…), errors and warnings
- formatting with `af fmt` (`textDocument/formatting`)
- go to definition:
  - a variable to its first typed use
  - a loop alias to its loop
  - a `.title` or `.tool` to the Go code generated for it
  - a `.route` query to the sqlc method that runs it
- rename for variable path segments and loop aliases
- hover for variables, operators, `.tool` parameters, `.route` bindings, `.computer`, and the built-in tools an agent's `.tools` names. A route's hover shows where each query argument comes from: path, caller, body or query string.
- completion for directives (aware of the `.tool` or `.route` section you're in), variables, types, `.param` types and operators
- document symbols for prompts, variables, tools with their parameters, and routes
- semantic tokens

Positions are UTF-16, as LSP requires, so emoji and non-ASCII text in prompts don't shift columns.

**Neovim** (0.11+):

```lua
vim.filetype.add({ extension = { af = "agentflow" } })
vim.lsp.config("agentflow", {
  cmd = { "go", "tool", "af", "lsp" }, -- or { "af", "lsp" }
  filetypes = { "agentflow" },
  root_markers = { "go.mod" },
})
vim.lsp.enable("agentflow")
```

**Helix** (`languages.toml`):

```toml
[language-server.agentflow]
command = "go"
args = ["tool", "af", "lsp"]

[[language]]
name = "agentflow"
scope = "source.agentflow"
file-types = ["af"]
roots = ["go.mod"]
language-servers = ["agentflow"]
```

The companion VS Code extension lives at `https://github.com/omniaura/agentflow-vscode` and can launch the LSP automatically.

## Agent Skills

`af` ships the agent skill that teaches coding agents such as Claude Code and Codex to write `.af` files: the syntax, the generated Go API, and the fmt, gen and check workflow. Install it into your repository:

    go tool af skills install

This writes `.agents/skills/agentflow/SKILL.md`. It also writes `.claude/skills/agentflow/SKILL.md` when the repository has a `.claude` directory that doesn't already share `.agents/skills` through a symlink. Use `--dir` to choose other directories.

Run it again after upgrading af to upgrade the skill. Each installed file carries a version stamp and a hash. A file you haven't edited is replaced. A file you have edited is kept, unless you pass `--force`.

`af skills print` writes the skill to stdout.

A second skill, `agentflow-migrate`, is installed alongside it. It walks a coding agent through moving hand-written code into `.af` one site at a time, using `af survey` to find candidates. For each site the agent writes the declaration, switches the callers, deletes the old code, and pins the old behaviour with a test. The skill also covers resolving upgrade conflicts. `af skills print agentflow-migrate` shows it.

## Ejecting the Runtime

Code generated for `.tool`, `.route` and `.agent` imports small runtime packages, `aftool`, `afhttp`, `afagent`, `afvfs` and `afcomputer`, from `github.com/omniaura/agentflow/runtime`. Like shadcn/ui, you can pop them out into your own repository and own them:

    go tool af eject          # or: af eject aftool
    go tool af gen prompts ./...

The adapters `afanthropic` and `afopenai`, and `afembed`, `afmodel` and `afprivacy`, are ejected only when named: `af eject afanthropic afmodel`. Ejected, they are your LLM gateway, and you can add routing, logging or your own retry rules to them. Ejected packages import each other's copies. If you eject a package after something that imports it, `af eject` updates the earlier copy and keeps your edits.

`af eject` copies the packages to `internal/agentflow/<package>` (choose another place with `--dir`) and records them in `agentflow.json` at the module root. From then on, `af gen` makes generated code import your copies. Their only dependencies are the model SDKs (for the adapters) and `go-kit/errs` (for `afhttp`), so a module that ejects everything doesn't need agentflow as a library at all.

Edit the copies freely. To upgrade them after upgrading af, run `af eject` again:

| Your copy | What happens |
| --- | --- |
| unedited | replaced with the new version |
| edited | merged three ways with the version it came from (fetched from the Go module cache), keeping your edits; overlapping changes are left as conflict markers and `af eject` exits non-zero |
| written by hand, or the original isn't available | kept, with the new version written next to it as `<file>.af-new` |

Files a new version drops are removed unless you've edited them. `--force` replaces edited files instead of merging. Each copied file records its af version and a content hash in an `agentflow-vendored:` comment. Leave that comment in place so upgrades can tell your edits apart.

## Upgrading

    go tool af upgrade          # or: go tool af upgrade v0.14.0

`af upgrade` moves the module's `af` tool pin to the new version, then uses that af to:
1. upgrade the runtime packages listed in `agentflow.json`, merging your edits (`af eject`)
2. upgrade the installed skills (`af skills install`)
3. regenerate every `_af.go` (`af gen prompts .`)
4. check the result (`af check ./...`)

It stops at the first failing step. If ejected files have merge conflicts, resolve the markers and run it again. The module must pin af with `go get -tool github.com/omniaura/agentflow/cmd/af`.

## Surveying a Codebase

`af survey [dir]` estimates how much of a Go module agentflow could define. It finds hand-written LLM tool schemas (`.tool`), structured-output schemas (`.output`), HTTP handlers that only serve one sqlc query (`.route`), handlers that run a sqlc read, check it in Go, then run a sqlc write (`.route` + `.empty`, with the check moved into the SQL), long prompt strings (`.title`), hand-written tool-calling loops (`.agent`), meaning loops that call a model, read its tool calls and send results back, and LLM gateway code (`afmodel`). The gateway code it counts is loops that retry a model call after errors, fallbacks to another model or provider, and token-usage reads. Loops that give up on an error but ask again until an answer passes a check count as structured outputs (`retry until valid`), which an agent with `.returns` and `Check` replaces. Gateway code counts only in files that import a model SDK or sit in a package named like a gateway (`llm`, `inference`). It reports them next to the code agentflow and sqlc already generate:

    candidates for .af                               sites    lines of hand-written
      tool schemas (.tool)                             122     1966 0.4%
      single-query handlers (.route)                   205     6587 1.3%
      read-check-write handlers (.route + .empty)       18      850 0.2%
      tool-calling loops (.agent)                        9     2666 0.5%
      ...

`--top N` lists the largest sites of each kind, so you know where to start, and `--json` prints the full report. The survey reads source syntactically with heuristics, so treat its numbers as an estimate to steer migration, not a measurement.

## CLI Usage

Generate Go code from .af templates:

    af gen prompts [directory]

**Options:**
- `-d, --dir`: Directory containing .af files (default: current directory)

**Example:**

    af gen prompts examples/simple

Check generated code, formatting and lint (see [Checking Generated Code in CI](#checking-generated-code-in-ci)):

    af check ./...

Format and lint .af files:

    af fmt --write --dir .
    af lint --dir .

## Releases

### Typed slice loops

Use a Go slice type and a lexical alias:

    .title system
    <*extensions []Extension as extension>
    <!extension.name>: <!extension.text>
    </extensions>

    .title user
    <*names []string as name>Hello <!name>!</names>
    <*scores []int as score><!score>,</scores>

Declare Extension alongside the generated Go file. Exported fields use the
existing dot notation. Annotate non-string fields, for example
<!extension.priority int>. Nested loops retain access to outer aliases;
shadowing active aliases is rejected. Close each block with its source path.
Nil and empty slices render nothing; whitespace repeats exactly in slice order.
No separators are inserted. Conditions and their else branches work inside loops.

Local named Go types, pointers and nested slices are accepted as element types.
Use concrete struct slices for nested field access; Go compilation checks fields.
Direct non-string values use fmt.Sprint. Custom String methods retain their own
semantics. Nil pointers may be printed, but dereferencing one through nested
field access has ordinary Go panic behavior. Input strings are data and are
never parsed as templates. Non-loop templates retain existing generation.


Release history and changelogs are tracked in GitHub Releases:

- `https://github.com/omniaura/agentflow/releases`
