package rdb

import "fmt"

// 错误码稳定，测试和前端可以按码判断，消息面向用户，用中文。
const (
	CodeSyntax          = "SYNTAX"
	CodeUndefinedTable  = "UNDEFINED_TABLE"
	CodeUndefinedColumn = "UNDEFINED_COLUMN"
	CodeAmbiguous       = "AMBIGUOUS_COLUMN"
	CodeDuplicateObject = "DUPLICATE_OBJECT"
	CodeDuplicateColumn = "DUPLICATE_COLUMN"
	CodeUniqueViolation = "UNIQUE_VIOLATION"
	CodeCardinality     = "MERGE_CARDINALITY_VIOLATION"
	CodeTypeMismatch    = "TYPE_MISMATCH"
	CodeConflictTarget  = "CONFLICT_TARGET_INVALID"
	CodeValueCount      = "VALUE_COUNT_MISMATCH"
	CodeNotNull         = "NOT_NULL_VIOLATION"
	CodeInvalidState    = "INVALID_STATE"
)

// Error 是引擎对外返回的结构化错误。
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// Detail 用来附带冲突行号等机器可读信息。
	Detail map[string]any `json:"detail,omitempty"`
}

func (e *Error) Error() string { return e.Message }

func rdbErr(code, format string, args ...any) error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

func errCode(err error) string {
	if e, ok := err.(*Error); ok {
		return e.Code
	}
	return ""
}
