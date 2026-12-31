package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// The sandbox keeps untrusted SQL away from files, but not from memory, time and
// bugs. DuckDB's memory limit does not cover the texts that functions build, it
// cannot be interrupted while it plans a query, and some functions crash the
// process. So a query can only use what is known here, and has a limited size
// after everything that it names is put in place.
const (
	maxQueryBytes  = 10_000
	maxQueryParts  = 1000
	maxQueryTables = 32
	maxColumns     = 100
	// Each copy of a long text takes memory for thousands of rows per thread.
	maxLongTexts = 4

	maxGroupingSets = 32
	maxListItems    = 20
	maxFormatBytes  = 100
	maxShortText    = 1000
)

// tables are those that a query can use.
var tables = map[string]table{
	"logs": newTable("message metadata",
		"timestamp service_name level trace_id span_id duration_ms"),
	"spans": newTable("name metadata",
		"timestamp service_name kind is_error trace_id span_id parent_span_id duration_ms"),
	"usage_daily": newTable("",
		"day signal service_name level received_events received_bytes sampled_out_events"),
}

func newTable(long, short string) table {
	columns := map[string]column{}
	for name := range set(long) {
		columns[name] = column{long: true, sure: true}
	}
	for name := range set(short) {
		columns[name] = column{sure: true}
	}
	return table{weight: weight{parts: 10, tables: 1}, width: len(columns), long: long != "", columns: columns}
}

// describeColumns are the columns of DESCRIBE and SUMMARIZE.
var describeColumns = strings.Fields(`column_name column_type null key default extra min max approx_unique avg std q25 q50
	q75 count null_percentage`)

// shortFunctions return a number, a time, a boolean or a short text.
var shortFunctions = set(`
	+ - * / // % ~~ !~~ ~~* !~~* ~~~

	approx_count_distinct approx_quantile avg bool_and bool_or corr count count_if count_star countif mad mean
	quantile_cont stddev stddev_pop stddev_samp sum var_pop var_samp variance

	cume_dist dense_rank ntile percent_rank rank row_number

	abs ceil ceiling floor isfinite isnan ln log log10 log2 mod pow power round sign sqrt trunc

	char_length character_length contains ends_with ilike_escape instr len length like_escape not_ilike_escape
	not_like_escape position prefix regexp_full_match regexp_matches starts_with strlen strpos suffix

	age current_date current_timestamp date_add date_diff date_part date_sub date_trunc datediff datepart datesub
	datetrunc day dayname dayofweek epoch epoch_ms epoch_us get_current_timestamp hour isodow make_timestamp minute
	month monthname now quarter second strftime time_bucket timezone to_days to_hours to_microseconds
	to_milliseconds to_minutes to_seconds to_timestamp to_weeks today week year

	json_array_length json_contains json_exists json_type json_valid`)

// longFunctions can return a text that is as long as their input.
var longFunctions = set(`
	any_value arg_max arg_min first last max max_by median min min_by mode quantile quantile_disc
	first_value lag last_value lead nth_value
	greatest if least nullif
	lcase left lower ltrim regexp_extract right rtrim split_part substr substring trim ucase upper
	-> ->> array_extract json_extract json_extract_string struct_extract`)

var (
	// With more arguments, these return a list of any length.
	maxArguments = map[string]int{"max": 1, "min": 1, "arg_max": 2, "arg_min": 2, "max_by": 2, "min_by": 2}

	// The second argument of these must be fixed: it could make them slow, or
	// return more than they are given.
	fixedSecond = set("-> ->> json_extract json_extract_string regexp_extract regexp_full_match regexp_matches")

	quantiles = set("approx_quantile quantile quantile_cont quantile_disc")

	shortTypes = set(`
		bigint bool boolean date datetime decimal double float float4 float8 hugeint int int1 int2 int4 int8 integer
		interval numeric real smallint time timestamp timestamptz timestamp_ms timestamp_ns timestamp_s tinyint ubigint
		uinteger usmallint utinyint`)
	longTypes = set("bpchar char json string text varchar")

	joinTypes = set("INNER LEFT RIGHT FULL OUTER")

	// What else an expression can be made of. Functions, casts, columns, stars
	// and subqueries have checks of their own.
	simpleExpressions = set("BETWEEN CASE COMPARISON CONJUNCTION CONSTANT OPERATOR")
)

func set(words string) map[string]bool {
	out := map[string]bool{}
	for _, word := range strings.Fields(words) {
		out[word] = true
	}
	return out
}

type object = map[string]any

// weight is the size of a part of a query, with everything that it refers to.
type weight struct{ parts, tables, longTexts int }

func (w *weight) add(other weight) error {
	w.parts += other.parts
	w.tables += other.tables
	w.longTexts += other.longTexts
	switch {
	case w.parts > maxQueryParts || w.tables > maxQueryTables:
		return errors.New("the query is too complex, split it into several")
	case w.longTexts > maxLongTexts:
		return fmt.Errorf("the query handles long texts more than %d times: use message, name and metadata less often", maxLongTexts)
	}
	return nil
}

// table is something that a query can read from.
type table struct {
	weight  weight
	width   int  // the number of columns
	long    bool // if any column can have long texts
	columns map[string]column
}

// column is a column with a known name.
type column struct {
	long bool // if it can have long texts
	sure bool // if DuckDB certainly finds a column with this name
}

// value is what an expression results in.
type value struct {
	weight
	long bool
}

// scope is what the parts of one SELECT can refer to.
type scope struct {
	ctes    map[string]table
	from    map[string]table // by alias
	aliases map[string]value // of the select list, which DuckDB inserts for their name
	outer   *scope           // of the query around this one
}

// column finds what a name means, and refuses what is not a column. Without
// this, the name of a table would stand for a whole row, which can grow without
// limit when it is made into a text again and again.
func (s *scope) column(name string) (value, error) {
	for ; s != nil; s = s.outer {
		out, isAlias := s.aliases[name]
		found, sure := false, false
		for _, t := range s.from {
			c, ok := t.columns[name]
			out.long, found, sure = out.long || c.long, found || ok, sure || c.sure
		}
		if _, isTable := s.from[name]; isTable && !sure {
			return out, fmt.Errorf("%s is a table here, name one of its columns", name)
		}
		if found || isAlias {
			return out, nil
		}
	}
	if name == "current_date" || name == "current_timestamp" {
		return value{}, nil
	}
	if strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789_") != "" {
		return value{long: true}, nil // DuckDB's name for an expression, such as "max(level)"
	}
	return value{}, fmt.Errorf("there is no column %q", name)
}

// checkUntrusted refuses a query that is not a single SELECT, or that uses
// anything that is not allowed. DuckDB parses it, so that both always agree on
// what it means.
func checkUntrusted(ctx context.Context, conn *sql.Conn, query string) error {
	if len(query) > maxQueryBytes {
		return fmt.Errorf("the query is longer than %d bytes", maxQueryBytes)
	}
	var raw string
	if err := conn.QueryRowContext(ctx, "SELECT json_serialize_sql(?::VARCHAR)::VARCHAR", query).Scan(&raw); err != nil {
		return err
	}
	var parsed struct {
		Error        bool   `json:"error"`
		ErrorMessage string `json:"error_message"`
		Statements   []struct {
			Node object `json:"node"`
		} `json:"statements"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return fmt.Errorf("read the parsed query: %w", err)
	}
	if parsed.Error {
		return errors.New(parsed.ErrorMessage)
	}
	if len(parsed.Statements) != 1 {
		return errors.New("want a single SELECT statement")
	}
	result, err := checkQuery(parsed.Statements[0].Node, nil, nil)
	if err == nil && result.width > maxColumns {
		err = fmt.Errorf("the result has more than %d columns", maxColumns)
	}
	return err
}

func text(node object, key string) string {
	s, _ := node[key].(string)
	return s
}

// name returns an identifier in a form that can be compared.
func name(node object, key string) string { return lower(text(node, key)) }

// lower only changes ASCII letters, as DuckDB does to compare identifiers.
func lower(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

func child(node object, key string) object {
	o, _ := node[key].(object)
	return o
}

func children(node object, key string) []object {
	list, _ := node[key].([]any)
	out := make([]object, 0, len(list))
	for _, item := range list {
		if o, ok := item.(object); ok {
			out = append(out, o)
		}
	}
	return out
}

// checkQuery checks a SELECT or a UNION. It can use the given CTEs, and what is
// in the scope around it.
func checkQuery(node object, ctes map[string]table, outer *scope) (table, error) {
	in := &scope{ctes: map[string]table{}, from: map[string]table{}, aliases: map[string]value{}, outer: outer}
	maps.Copy(in.ctes, ctes)
	out := table{columns: map[string]column{}}
	for _, item := range children(child(node, "cte_map"), "map") {
		definition := child(item, "value")
		cte, err := checkQuery(child(definition, "query_node"), in.ctes, outer)
		if err != nil {
			return out, err
		}
		rename(&cte, definition["aliases"])
		in.ctes[name(item, "key")] = cte
		if err := out.weight.add(cte.weight); err != nil {
			return out, err
		}
		if err := checkRest(definition, in, &out.weight, "query_node"); err != nil {
			return out, err
		}
	}

	switch text(node, "type") {
	case "SET_OPERATION_NODE":
		if err := checkRest(node, in, &out.weight, "cte_map", "children", "modifiers"); err != nil {
			return out, err
		}
		// The names are those of the first part, or of all with BY NAME.
		for i, part := range children(node, "children") {
			t, err := checkQuery(part, in.ctes, outer)
			if err != nil {
				return out, err
			}
			out.width = max(out.width, t.width)
			out.long = out.long || t.long
			for name, c := range t.columns {
				out.add(name, column{long: c.long, sure: c.sure && i == 0})
			}
			if err := out.weight.add(t.weight); err != nil {
				return out, err
			}
		}
		if out.long {
			for name, c := range out.columns {
				out.columns[name] = column{long: true, sure: c.sure}
			}
		}
	case "SELECT_NODE":
		if err := checkSelect(node, in, &out); err != nil {
			return out, err
		}
	default:
		return out, errors.New("only plain SELECT queries are allowed, and no recursive ones")
	}

	// ORDER BY and LIMIT come last. They can use the names of the results.
	results := table{columns: map[string]column{}}
	for name, c := range out.columns {
		results.add(name, column{long: c.long})
	}
	in.from[" results"] = results
	v, err := checkAll(node["modifiers"], in)
	if err != nil {
		return out, err
	}
	return out, out.weight.add(v.weight)
}

func checkSelect(node object, in *scope, out *table) error {
	if err := checkFrom(child(node, "from_table"), in, &out.weight); err != nil {
		return err
	}
	width, long := 0, false
	for _, t := range in.from {
		width += t.width
		long = long || t.long
	}

	for _, item := range children(node, "select_list") {
		v, err := checkExpression(item, in)
		if err != nil {
			return err
		}
		alias := name(item, "alias")
		switch {
		case text(item, "class") == "STAR":
			out.width += width
			v.parts += width
			v.long = long
			for name, long := range starColumns(item, in) {
				out.add(name, column{long: long})
			}
		case alias != "":
			in.aliases[alias] = v
			out.add(alias, column{long: v.long, sure: true})
			out.width++
		default:
			if path := columnPath(item); len(path) > 0 {
				out.add(path[len(path)-1], column{long: v.long, sure: true})
			}
			out.width++
		}
		out.long = out.long || v.long
		if err := out.weight.add(v.weight); err != nil {
			return err
		}
	}

	if sets, _ := node["group_sets"].([]any); len(sets) > maxGroupingSets {
		return fmt.Errorf("more than %d grouping sets are not allowed", maxGroupingSets)
	}
	return checkRest(node, in, &out.weight, "cte_map", "from_table", "select_list", "modifiers")
}

// checkRest checks all of node except for the keys that were checked separately.
func checkRest(node object, in *scope, total *weight, except ...string) error {
	for key, part := range node {
		if slices.Contains(except, key) {
			continue
		}
		v, err := checkAll(part, in)
		if err != nil {
			return err
		}
		if err := total.add(v.weight); err != nil {
			return err
		}
	}
	return nil
}

// starColumns returns the columns that a star can stand for, and if they are
// long.
func starColumns(star object, in *scope) map[string]bool {
	out := map[string]bool{}
	for _, t := range in.from {
		for name, c := range t.columns {
			out[name] = out[name] || c.long
		}
	}
	excluded, _ := star["exclude_list"].([]any)
	for _, column := range excluded {
		s, _ := column.(string)
		delete(out, lower(s))
	}
	for _, column := range children(star, "qualified_exclude_list") {
		delete(out, name(column, "column"))
	}
	for _, renamed := range children(star, "rename_list") {
		delete(out, name(child(renamed, "key"), "column"))
		out[name(renamed, "value")] = true // not known to be short
	}
	for _, replaced := range children(star, "replace_list") {
		out[name(replaced, "key")] = true
	}
	return out
}

func (t *table) add(name string, c column) {
	old := t.columns[name]
	t.columns[name] = column{long: old.long || c.long, sure: old.sure || c.sure}
}

// rename applies a list of column names, as in t(a, b).
func rename(t *table, aliases any) {
	list, _ := aliases.([]any)
	if len(list) == 0 {
		return
	}
	t.columns = map[string]column{}
	for _, alias := range list {
		if s, ok := alias.(string); ok {
			t.add(lower(s), column{long: t.long, sure: true})
		}
	}
}

// checkFrom adds what a FROM clause reads to the scope and to total.
func checkFrom(node object, in *scope, total *weight) error {
	// Such as TABLESAMPLE.
	if err := checkRest(node, in, total, "left", "right", "condition", "subquery", "values", "query"); err != nil {
		return err
	}
	alias := name(node, "alias")
	var t table
	switch kind := text(node, "type"); kind {
	case "EMPTY":
		return nil
	case "BASE_TABLE":
		// The parser accepts the name of a file, and system tables.
		path, _ := child(node, "qualified_name")["path"].([]any)
		source := name(node, "table_name")
		cte, isCTE := in.ctes[source]
		ours, isOurs := tables[source]
		switch {
		case len(path) != 1 || !isCTE && !isOurs:
			return fmt.Errorf("%q is not a table here, use logs, spans or usage_daily, without a schema", text(node, "table_name"))
		case isCTE:
			t = cte
		default:
			t = ours
		}
		if alias == "" {
			alias = source
		}
	case "SUBQUERY":
		var err error
		if t, err = checkQuery(child(child(node, "subquery"), "node"), in.ctes, in); err != nil {
			return err
		}
		if alias == "" {
			alias = "unnamed_subquery" // as in DuckDB
		}
	case "JOIN":
		// SEMI and ANTI hide the columns of one side.
		if how := text(node, "join_type"); !joinTypes[how] {
			return fmt.Errorf("the join type %s is not allowed, use IN or EXISTS", how)
		}
		for _, side := range []string{"left", "right"} {
			if err := checkFrom(child(node, side), in, total); err != nil {
				return err
			}
		}
		v, err := checkAll(node["condition"], in)
		if err != nil {
			return err
		}
		return total.add(v.weight)
	case "EXPRESSION_LIST":
		v, err := checkAll(node["values"], in)
		if err != nil {
			return err
		}
		t = table{weight: v.weight, long: v.long, columns: map[string]column{}}
		if rows, _ := node["values"].([]any); len(rows) > 0 {
			columns, _ := rows[0].([]any)
			t.width = len(columns)
			for i := range columns {
				t.add("col"+strconv.Itoa(i), column{long: v.long, sure: true})
			}
		}
	case "SHOW_REF":
		if how := text(node, "show_type"); node["query"] == nil || how != "DESCRIBE" && how != "SUMMARY" {
			return errors.New("SHOW is not allowed, use DESCRIBE logs")
		}
		var err error
		if t, err = checkQuery(child(node, "query"), in.ctes, in); err != nil {
			return err
		}
		t.width, t.columns = len(describeColumns), map[string]column{}
		for _, name := range describeColumns {
			t.add(name, column{long: t.long})
		}
	default:
		return fmt.Errorf("%s is not allowed in FROM", kind)
	}
	rename(&t, node["column_name_alias"])
	for used := 0; ; used++ {
		key := alias
		if used > 0 || alias == "" {
			key += " " + strconv.Itoa(used)
		}
		if _, taken := in.from[key]; !taken {
			in.from[key] = t
			break
		}
	}
	return total.add(t.weight)
}

// checkAll checks all expressions in a part of the parsed query. The result is
// long if one of them is.
func checkAll(part any, in *scope) (value, error) {
	var out value
	var items []any
	switch part := part.(type) {
	case []any:
		items = part
	case object:
		if text(part, "class") != "" {
			return checkExpression(part, in)
		}
		if part["cte_map"] != nil || part["from_table"] != nil {
			return out, errors.New("a query is not allowed here")
		}
		if part["null_order"] != nil && child(part, "expression")["class"] == "STAR" {
			return checkParts(child(part, "expression"), in) // ORDER BY ALL
		}
		for _, item := range part {
			items = append(items, item)
		}
	}
	for _, item := range items {
		v, err := checkAll(item, in)
		if err != nil {
			return out, err
		}
		out.long = out.long || v.long
		if err := out.add(v.weight); err != nil {
			return out, err
		}
	}
	return out, nil
}

// checkParts checks everything that an expression contains.
func checkParts(node object, in *scope) (value, error) {
	parts := make([]any, 0, len(node))
	for _, part := range node {
		parts = append(parts, part)
	}
	return checkAll(parts, in)
}

func columnPath(node object) []string {
	if text(node, "class") != "COLUMN_REF" {
		return nil
	}
	var out []string
	names, _ := node["column_names"].([]any)
	for _, part := range names {
		s, _ := part.(string)
		out = append(out, lower(s))
	}
	return out
}

func checkExpression(node object, in *scope) (value, error) {
	out := value{weight: weight{parts: 1}}
	class := text(node, "class")
	switch class {
	case "COLUMN_REF":
		path := columnPath(node)
		if len(path) == 0 {
			return out, errors.New("a column without a name")
		}
		column, err := in.column(path[len(path)-1])
		if err != nil {
			return out, err
		}
		out.long = column.long
		return out, out.add(column.weight)
	case "SUBQUERY":
		t, err := checkQuery(child(child(node, "subquery"), "node"), in.ctes, in)
		if err != nil {
			return out, err
		}
		out.long = t.long
		compared, err := checkAll(node["child"], in)
		if err != nil {
			return out, err
		}
		return out, errors.Join(out.add(t.weight), out.add(compared.weight))
	}

	node, listItems, err := withoutList(node)
	if err != nil {
		return out, err
	}
	parts, err := checkParts(node, in)
	if err != nil {
		return out, err
	}
	if err := out.add(parts.weight); err != nil {
		return out, err
	}
	copies := 0
	switch class {
	case "STAR":
		if node["columns"] == true {
			return out, errors.New("COLUMNS is not allowed, name the columns")
		}
	case "FUNCTION", "WINDOW":
		var arguments []object
		for _, argument := range children(node, "arguments") {
			arguments = append(arguments, child(argument, "expression"))
		}
		if out.long, copies, err = checkFunction(name(node, "function_name"), arguments, parts.long); err != nil {
			return out, err
		}
	case "LAMBDA":
		// The parser cannot tell the JSON operator in a->'b' from a lambda
		// function. No function that takes a lambda is allowed.
		if out.long, copies, err = checkFunction("->", []object{nil, child(node, "expr")}, parts.long); err != nil {
			return out, err
		}
	case "CAST", "TYPE":
		if class == "TYPE" {
			node = object{"type_expr": node}
		}
		kind := name(child(node, "type_expr"), "type_name")
		if !shortTypes[kind] && !longTypes[kind] {
			return out, fmt.Errorf("the type %q is not allowed", kind)
		}
		if parts.long && longTypes[kind] {
			out.long, copies = true, 1
		}
	default:
		if !simpleExpressions[class] {
			return out, fmt.Errorf("%s is not allowed", lower(class))
		}
		switch class {
		case "CONSTANT":
			out.long = len(literal(node)) > maxShortText
		case "OPERATOR", "CASE":
			out.long = parts.long
			if text(node, "type") == "ARRAY_SLICE" && parts.long {
				copies = 1
			}
		}
	}
	return out, out.add(weight{longTexts: copies * max(1, listItems)})
}

// literal returns the text of a constant.
func literal(node object) string {
	if node == nil || node["class"] != "CONSTANT" {
		return ""
	}
	return text(child(node, "literal"), "text")
}

// checkFunction returns if a function results in a long text, and how many
// copies of one it makes.
func checkFunction(name string, arguments []object, longInput bool) (long bool, copies int, err error) {
	if name == "list_value" {
		return false, 0, errors.New("lists are only allowed as the argument of quantile functions, use IN (...) to compare")
	}
	if !shortFunctions[name] && !longFunctions[name] {
		return false, 0, fmt.Errorf("the function %s is not allowed, use common aggregate, text, time and JSON functions", name)
	}
	if limit, ok := maxArguments[name]; ok && len(arguments) > limit {
		return false, 0, fmt.Errorf("%s can have only %d arguments", name, limit)
	}
	if fixedSecond[name] {
		if len(arguments) < 2 || arguments[1]["class"] != "CONSTANT" {
			return false, 0, fmt.Errorf("the second argument of %s must be a fixed text", name)
		}
		// A path with a wildcard returns a list that can repeat its input.
		if !strings.HasPrefix(name, "regexp") && strings.Contains(literal(arguments[1]), "*") {
			return false, 0, errors.New("wildcards in JSON paths are not allowed")
		}
	}
	switch name {
	case "strftime":
		// Either argument can be the format.
		short, fixed := !longInput, false
		for _, argument := range arguments {
			fixed = fixed || literal(argument) != ""
			short = short && len(literal(argument)) <= maxFormatBytes
		}
		if !short || !fixed {
			return false, 0, fmt.Errorf("strftime needs a fixed format of up to %d bytes", maxFormatBytes)
		}
	case "left", "right", "substr", "substring":
		// The last argument is a length, unless there is only a start.
		if len(arguments) == 3 || len(arguments) == 2 && !strings.HasPrefix(name, "substr") {
			if n, err := strconv.Atoi(literal(arguments[len(arguments)-1])); err == nil && n >= 0 && n <= maxShortText {
				return false, 0, nil
			}
		}
	}
	if longFunctions[name] && longInput {
		return true, 1, nil
	}
	return false, 0, nil
}

// withoutList takes the list of a quantile function, such as [0.5, 0.95], out of
// its arguments and returns the length. Lists are not allowed anywhere else.
func withoutList(node object) (object, int, error) {
	arguments, _ := node["arguments"].([]any)
	if text(node, "class") != "FUNCTION" || !quantiles[name(node, "function_name")] || len(arguments) != 2 {
		return node, 0, nil
	}
	second, _ := arguments[1].(object)
	list := child(second, "expression")
	if name(list, "function_name") != "list_value" {
		return node, 0, nil
	}
	items := children(list, "arguments")
	if len(items) > maxListItems {
		return nil, 0, fmt.Errorf("a list can have only %d items", maxListItems)
	}
	for _, item := range items {
		if child(item, "expression")["class"] != "CONSTANT" {
			return nil, 0, errors.New("a list can only have fixed values")
		}
	}
	node = maps.Clone(node)
	node["arguments"] = arguments[:1]
	return node, len(items), nil
}
