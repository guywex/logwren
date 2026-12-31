package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const maxQueryBytes = 10_000

// The sandbox keeps untrusted SQL away from files, but not from memory and
// bugs: DuckDB's memory limit does not cover the texts that functions such as
// repeat() build, and some functions crash the process on unusual arguments.
// So only these can be used. None of them returns much more than it is given.
var allowedFunctions = set(`
	+ - * / // % ~~ !~~ ~~* !~~* ~~~ -> ->>

	any_value approx_count_distinct approx_quantile arg_max arg_min avg bool_and bool_or corr count count_if count_star
	countif first last max max_by mean median min min_by mode quantile quantile_cont quantile_disc stddev stddev_pop
	stddev_samp string_agg sum var_pop var_samp variance

	cume_dist dense_rank first_value lag last_value lead nth_value ntile percent_rank rank row_number

	abs ceil ceiling floor greatest least ln log log10 log2 nullif pow power round sign sqrt trunc

	contains ends_with ilike_escape instr left length like_escape lower ltrim not_ilike_escape not_like_escape position
	prefix regexp_extract regexp_full_match regexp_matches right rtrim split_part starts_with strlen strpos substr
	substring suffix trim upper

	age current_date current_timestamp date_add date_diff date_part date_sub date_trunc datediff datepart datesub
	datetrunc day dayofweek epoch epoch_ms epoch_us get_current_timestamp hour isodow make_timestamp minute month now
	second strftime time_bucket timezone to_days to_hours to_microseconds to_milliseconds to_minutes to_seconds
	to_timestamp to_weeks today week year

	array_extract json_array_length json_contains json_exists json_extract json_extract_string json_type json_valid
	list_value struct_extract`)

// These can return much more than they are given unless an argument is fixed.
var needConstant = set("-> ->> json_extract json_extract_string strftime")

var allowedTypes = set(`
	bigint boolean date decimal double float hugeint integer interval json smallint time timestamp
	timestamp_ms timestamp_ns timestamp_s tinyint ubigint uinteger usmallint utinyint varchar`)

func set(words string) map[string]bool {
	out := map[string]bool{}
	for _, word := range strings.Fields(words) {
		out[word] = true
	}
	return out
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
		Statements   []any  `json:"statements"`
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
	return checkNode(parsed.Statements[0])
}

func checkNode(node any) error {
	switch node := node.(type) {
	case []any:
		for _, item := range node {
			if err := checkNode(item); err != nil {
				return err
			}
		}
	case map[string]any:
		if err := checkObject(node); err != nil {
			return err
		}
		for _, item := range node {
			if err := checkNode(item); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkObject(node map[string]any) error {
	if name, ok := node["function_name"].(string); ok {
		if err := checkFunction(strings.ToLower(name), node); err != nil {
			return err
		}
	}
	if name, ok := node["type_name"].(string); ok && !allowedTypes[strings.ToLower(name)] {
		return fmt.Errorf("the type %s is not allowed", name)
	}
	switch node["type"] {
	case "RECURSIVE_CTE_NODE":
		return errors.New("recursive queries are not allowed")
	case "LAMBDA":
		// The parser cannot tell the JSON operator in a->'b' from a lambda
		// function. No function that takes a lambda is allowed.
		return checkFunction("->", map[string]any{"arguments": []any{map[string]any{"expression": node["expr"]}}})
	}
	return nil
}

func checkFunction(name string, node map[string]any) error {
	if !allowedFunctions[name] {
		return fmt.Errorf("the function %s is not allowed, use common aggregate, text, time and JSON functions", name)
	}
	arguments, _ := node["arguments"].([]any)
	constants := 0
	for _, argument := range arguments {
		wrapper, _ := argument.(map[string]any)
		expression, _ := wrapper["expression"].(map[string]any)
		if expression["class"] != "CONSTANT" {
			continue
		}
		constants++
		literal, _ := expression["literal"].(map[string]any)
		// A path with a wildcard returns a list that can repeat its input.
		if text, _ := literal["text"].(string); strings.Contains(text, "*") && slices.Contains([]string{"->", "->>", "json_extract", "json_extract_string"}, name) {
			return errors.New("wildcards in JSON paths are not allowed")
		}
	}
	if needConstant[name] && constants == 0 {
		return fmt.Errorf("%s needs a fixed text as its argument", name)
	}
	if name == "list_value" && constants != len(arguments) {
		return errors.New("lists can only have fixed values")
	}
	return nil
}
