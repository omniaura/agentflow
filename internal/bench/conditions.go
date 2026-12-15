package bench

import (
	"cmp"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/omniaura/agentflow/pkg/token"
	"github.com/peyton-spencer/caseconv"
	"github.com/peyton-spencer/caseconv/bytcase"
)

func lookup(value any, path [][]byte) any {
	for _, part := range path {
		obj, _ := value.(map[string]any)
		var exists bool
		if value, exists = obj[string(part)]; !exists {
			if value, exists = obj[string(bytcase.ToLowerCamel(part))]; !exists {
				value = obj[string(caseconv.CaseCamel.BytCase(part))]
			}
		}
	}
	return value
}

func nonzero(value any) bool {
	switch v := value.(type) {
	case map[string]any:
		for _, child := range v {
			if nonzero(child) {
				return true
			}
		}
	case string:
		return v != ""
	case bool:
		return v
	case json.Number:
		n, _ := v.Float64()
		return n != 0
	case []any:
		return len(v) > 0
	}
	return false
}

func compare(value string, v token.VarInfo) (bool, error) {
	if strings.HasPrefix(v.Operand, "input.") {
		return false, errors.New("Field comparisons require generated Go.")
	}
	var order int
	switch v.Type {
	case "int":
		left, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return false, err
		}
		right, err := strconv.ParseInt(v.Operand, 10, 64)
		if err != nil {
			return false, err
		}
		order = cmp.Compare(left, right)
	case "float", "float32", "float64":
		bits := 64
		if v.Type == "float32" {
			bits = 32
		}
		left, err := strconv.ParseFloat(value, bits)
		if err != nil {
			return false, err
		}
		right, err := strconv.ParseFloat(v.Operand, bits)
		if err != nil {
			return false, err
		}
		order = cmp.Compare(left, right)
	case "bool":
		if v.Operator != "eq" && v.Operator != "ne" {
			return false, errors.New("Use eq or ne for booleans.")
		}
		order = strings.Compare(value, v.Operand)
	default:
		right, err := strconv.Unquote(v.Operand)
		if err != nil {
			return false, err
		}
		order = strings.Compare(value, right)
	}
	switch v.Operator {
	case "eq":
		return order == 0, nil
	case "ne":
		return order != 0, nil
	case "lt":
		return order < 0, nil
	case "lte":
		return order <= 0, nil
	case "gt":
		return order > 0, nil
	case "gte":
		return order >= 0, nil
	}
	return false, errors.New("Unknown comparison.")
}
