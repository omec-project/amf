// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// HandleDeregistrationAccept reports a deregistration only while DeregistrationTargetAccessType
// is set, and SendDeregistrationRequest is the only writer that sets it. So that function sets it
// before it builds the request, or every network-initiated deregistration that waits for the UE
// would go unreported, and clears it when the build fails, or a later DEREGISTRATION ACCEPT from
// a UE whose own request was not acted on would be reported as network-initiated. The tests in
// gmm set the field by hand, so only this sees the writer. Structural, because sending needs a
// RAN connection.
func TestSendDeregistrationRequestMarksTheDeregistrationItStarts(t *testing.T) {
	parsed, err := parser.ParseFile(token.NewFileSet(), "send.go", nil, 0)
	if err != nil {
		t.Fatalf("parsing send.go: %v", err)
	}
	var fn *ast.FuncDecl
	for _, decl := range parsed.Decls {
		if fd, ok := decl.(*ast.FuncDecl); ok && fd.Name.Name == "SendDeregistrationRequest" {
			fn = fd
			break
		}
	}
	if fn == nil {
		t.Fatal("no SendDeregistrationRequest in send.go; if it was renamed, move this guard with it")
	}

	// isTargetWrite reports whether stmt assigns amfUe.DeregistrationTargetAccessType, and what.
	isTargetWrite := func(stmt ast.Stmt) (string, bool) {
		as, ok := stmt.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
			return "", false
		}
		sel, ok := as.Lhs[0].(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "DeregistrationTargetAccessType" {
			return "", false
		}
		switch v := as.Rhs[0].(type) {
		case *ast.Ident:
			return v.Name, true
		case *ast.BasicLit:
			return v.Value, true
		}
		return "", true
	}
	isBuild := func(stmt ast.Stmt) bool {
		as, ok := stmt.(*ast.AssignStmt)
		if !ok || len(as.Rhs) != 1 {
			return false
		}
		call, ok := as.Rhs[0].(*ast.CallExpr)
		if !ok {
			return false
		}
		id, ok := call.Fun.(*ast.Ident)
		return ok && id.Name == "BuildDeregistrationRequest"
	}

	set, built := -1, -1
	for i, stmt := range fn.Body.List {
		if v, ok := isTargetWrite(stmt); ok && v == "accessType" && set < 0 {
			set = i
		}
		if isBuild(stmt) && built < 0 {
			built = i
		}
	}
	if built < 0 {
		t.Fatal("SendDeregistrationRequest no longer builds the request with BuildDeregistrationRequest")
	}
	if set < 0 || set > built {
		t.Fatal("SendDeregistrationRequest does not set DeregistrationTargetAccessType to the access it " +
			"acts on before building the request")
	}

	// The statement after the build is its error check, whose branch must clear the target.
	check, ok := fn.Body.List[built+1].(*ast.IfStmt)
	if !ok {
		t.Fatal("the build is not followed by its error check")
	}
	cleared := false
	for _, stmt := range check.Body.List {
		if v, ok := isTargetWrite(stmt); ok && v == "0" {
			cleared = true
		}
	}
	if !cleared {
		t.Error("a request that cannot be built leaves DeregistrationTargetAccessType set, so a later " +
			"DEREGISTRATION ACCEPT is reported as completing a network-initiated deregistration")
	}
}
