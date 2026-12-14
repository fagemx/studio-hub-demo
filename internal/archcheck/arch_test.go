package archcheck_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	root := filepath.Clean(filepath.Join(wd, "..", ".."))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("locate repo root from %s: %v", wd, err)
	}
	return root
}

// ---------- Rule 1: NO_OUTER_DB_IN_TX ----------

var forbiddenNonTxServiceCalls = map[string]string{
	"catalog.GetLine":           "a *Tx(tx, ...) query on tx",
	"catalog.GetTemplateBySlug": "a *Tx(tx, ...) helper",
	"billing.GetWallet":         "a *Tx(tx, ...) helper",
	"billing.ReserveCredits":    "billing.ReserveCreditsTx(tx, ...)",
	"billing.SettleCredits":     "billing.SettleCreditsTx(tx, ...)",
	"billing.SettleReservation": "billing.SettleCreditsTx(tx, ...)",
	"billing.RefundCredits":     "billing.RefundCreditsTx(tx, ...)",
	"billing.RefundReservation": "billing.RefundCreditsTx(tx, ...)",
}

var dbBackedServiceFields = map[string]bool{
	"billing":      true,
	"catalog":      true,
	"router":       true,
	"orchestrator": true,
	"engine":       true,
	"auth":         true,
	"asset":        true,
	"project":      true,
}

func isTxMethodDecl(fn *ast.FuncDecl) bool {
	if fn == nil || fn.Type == nil || fn.Type.Params == nil || !strings.HasSuffix(fn.Name.Name, "Tx") {
		return false
	}
	for _, field := range fn.Type.Params.List {
		star, ok := field.Type.(*ast.StarExpr)
		if !ok {
			continue
		}
		sel, ok := star.X.(*ast.SelectorExpr)
		if ok && sel.Sel.Name == "DB" {
			return true
		}
	}
	return false
}

func receiverIdentName(fn *ast.FuncDecl) string {
	if fn == nil || fn.Recv == nil || len(fn.Recv.List) == 0 || len(fn.Recv.List[0].Names) == 0 {
		return ""
	}
	return fn.Recv.List[0].Names[0].Name
}

func inspectTxBodyForOuterDB(fset *token.FileSet, body ast.Node, recvName string, contextLabel string) []string {
	var violations []string
	ast.Inspect(body, func(inner ast.Node) bool {
		// Check direct outer `<recv>.db` access inside tx closure or *Tx method.
		if s, ok := inner.(*ast.SelectorExpr); ok && s.Sel.Name == "db" {
			if id, ok := s.X.(*ast.Ident); ok && (id.Name == "s" || id.Name == "svc" || id.Name == "o" || (recvName != "" && id.Name == recvName)) {
				pos := fset.Position(s.Pos())
				violations = append(violations,
					"ARCH VIOLATION [NO_OUTER_DB_IN_TX] "+pos.String()+"\n"+
						"  Found outer DB reference `"+id.Name+".db` inside "+contextLabel+".\n"+
						"  WHY: Using outer DB inside an active transaction acquires a second pool connection and deadlocks under concurrency.\n"+
						"  FIX: Use the transaction handle `tx` directly (or pass `tx` into a `*Tx(tx, ...)` helper).")
			}
		}

		// Check non-transactional cross-service DB calls (e.g., s.catalog.GetLine(...), s.billing.SettleCredits(...)).
		if c, ok := inner.(*ast.CallExpr); ok {
			if outerSel, ok := c.Fun.(*ast.SelectorExpr); ok {
				if svcSel, ok := outerSel.X.(*ast.SelectorExpr); ok {
					svcName := svcSel.Sel.Name
					methodName := outerSel.Sel.Name
					key := svcName + "." + methodName
					if fix, bad := forbiddenNonTxServiceCalls[key]; bad {
						pos := fset.Position(c.Pos())
						violations = append(violations,
							"ARCH VIOLATION [NO_OUTER_DB_IN_TX] "+pos.String()+"\n"+
								"  Found non-transactional service call `"+key+"(...)` inside "+contextLabel+".\n"+
								"  WHY: That helper queries via outer `s.db`, exhausting the pool and self-deadlocking at low MaxOpenConns.\n"+
								"  FIX: Replace with "+fix+".")
					} else if dbBackedServiceFields[svcName] && !strings.HasSuffix(methodName, "Tx") {
						pos := fset.Position(c.Pos())
						violations = append(violations,
							"ARCH VIOLATION [NO_OUTER_DB_IN_TX] "+pos.String()+"\n"+
								"  Found non-Tx service call `"+key+"(...)` inside "+contextLabel+".\n"+
								"  WHY: Calling a non-`*Tx` method on a DB-backed service inside a transaction risks acquiring a second pool connection and deadlocking.\n"+
								"  FIX: Use a `*Tx(tx, ...)` variant or move the call outside the transaction.")
					}
				}
			}
		}
		return true
	})
	return violations
}

func checkOuterDBInTxSource(filename, src string) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return []string{"parse error in " + filename + ": " + err.Error()}
	}

	var violations []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		recvName := receiverIdentName(fn)

		if isTxMethodDecl(fn) {
			violations = append(violations, inspectTxBodyForOuterDB(fset, fn.Body, recvName, "`"+fn.Name.Name+"` (*Tx method)")...)
			continue
		}

		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Transaction" || len(call.Args) == 0 {
				return true
			}
			fnLit, ok := call.Args[0].(*ast.FuncLit)
			if !ok || fnLit.Body == nil {
				return true
			}
			violations = append(violations, inspectTxBodyForOuterDB(fset, fnLit.Body, recvName, "a Transaction(func(tx *gorm.DB)) closure")...)
			return false
		})
	}
	return violations
}

func TestNoOuterDBInsideTransactions(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	internalDir := filepath.Join(root, "internal")

	var allViolations []string
	err := filepath.WalkDir(internalDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		allViolations = append(allViolations, checkOuterDBInTxSource(filepath.ToSlash(rel), string(raw))...)
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal/: %v", err)
	}
	if len(allViolations) > 0 {
		t.Fatalf("\n%s", strings.Join(allViolations, "\n\n"))
	}
}

func TestDetectorCatchesOuterDBInTx(t *testing.T) {
	t.Parallel()
	badSrc := `package sample
func (s *Service) Bad() error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		_ = s.db.Where("id = ?", 1)
		_, _ = s.catalog.GetLine(ctx, "meme")
		_, _ = s.billing.VerifyConservation(ctx)
		return nil
	})
}
func (o *Orchestrator) BadOrch() error {
	return o.db.Transaction(func(tx *gorm.DB) error {
		_ = o.db.Where("id = ?", 1)
		return nil
	})
}
func (h *Handler) HelperTx(tx *gorm.DB) error {
	_ = h.db.Where("id = ?", 1)
	_, _ = h.billing.SettleCredits(ctx, in)
	return nil
}`
	got := checkOuterDBInTxSource("sample.go", badSrc)
	if len(got) != 6 {
		t.Fatalf("expected 6 violations from degradation fixture, got %d: %v", len(got), got)
	}
}

// ---------- Rule 2: NO_RAW_ERR_IN_HTTP_500 ----------

func checkRawErrInHTTP500Source(filename, src string) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return []string{"parse error in " + filename + ": " + err.Error()}
	}

	var violations []string
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) < 2 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "JSON" && sel.Sel.Name != "AbortWithStatusJSON") {
			return true
		}

		is500 := false
		switch statusArg := call.Args[0].(type) {
		case *ast.SelectorExpr:
			if statusArg.Sel.Name == "StatusInternalServerError" {
				is500 = true
			}
		case *ast.BasicLit:
			if statusArg.Value == "500" {
				is500 = true
			}
		}
		if !is500 {
			return true
		}

		ast.Inspect(call.Args[1], func(argNode ast.Node) bool {
			errCall, ok := argNode.(*ast.CallExpr)
			if !ok {
				return true
			}
			errSel, ok := errCall.Fun.(*ast.SelectorExpr)
			if ok && errSel.Sel.Name == "Error" && len(errCall.Args) == 0 {
				pos := fset.Position(errCall.Pos())
				violations = append(violations,
					"ARCH VIOLATION [NO_RAW_ERR_IN_HTTP_500] "+pos.String()+"\n"+
						"  Found raw `.Error()` inside an HTTP 500 JSON response payload.\n"+
						"  WHY: Exposing raw Go/SQL/driver error strings leaks internal schema, constraints, and host details.\n"+
						"  FIX: Route internal failures through `respondInternalError(c, deps, \"<safe_code>\", err)`.")
			}
			return true
		})
		return true
	})
	return violations
}

func TestNoRawErrorLeakInHTTP500(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	httpDir := filepath.Join(root, "internal", "httpapi")

	var allViolations []string
	err := filepath.WalkDir(httpDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		allViolations = append(allViolations, checkRawErrInHTTP500Source(filepath.ToSlash(rel), string(raw))...)
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal/httpapi: %v", err)
	}
	if len(allViolations) > 0 {
		t.Fatalf("\n%s", strings.Join(allViolations, "\n\n"))
	}
}

func TestDetectorCatchesRawHTTP500Leak(t *testing.T) {
	t.Parallel()
	badSrc := `package httpapi
func bad(c *gin.Context, err error) {
	c.JSON(http.StatusInternalServerError, gin.H{"error": "boom", "message": err.Error()})
}`
	got := checkRawErrInHTTP500Source("bad.go", badSrc)
	if len(got) != 1 {
		t.Fatalf("expected 1 violation from degradation fixture, got %d: %v", len(got), got)
	}
}

// ---------- Rule 3: NO_WHOLE_ROW_SAVE_IN_PATCH ----------

func checkWholeRowSaveInMethods(filename, src string, methods map[string]bool) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return []string{"parse error in " + filename + ": " + err.Error()}
	}
	var violations []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || !methods[fn.Name.Name] {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if ok && sel.Sel.Name == "Save" {
				pos := fset.Position(call.Pos())
				violations = append(violations,
					"ARCH VIOLATION [NO_WHOLE_ROW_SAVE_IN_PATCH] "+pos.String()+"\n"+
						"  Found whole-row `.Save(...)` inside `"+fn.Name.Name+"`.\n"+
						"  WHY: Whole-row Save writes stale fields back to PostgreSQL, silently reverting concurrent worker completions (active_master_*, active_take_id, stale).\n"+
						"  FIX: Use targeted `.Model(...).Where(...).Updates(map[string]any{...})` updating only requested columns.")
			}
			return true
		})
	}
	return violations
}

func TestNoWholeRowSaveInUpdateProjectOrShot(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	path := filepath.Join(root, "internal", "project", "service.go")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read internal/project/service.go: %v", err)
	}
	violations := checkWholeRowSaveInMethods("internal/project/service.go", string(raw), map[string]bool{
		"UpdateProject": true,
		"UpdateShot":    true,
	})
	if len(violations) > 0 {
		t.Fatalf("\n%s", strings.Join(violations, "\n\n"))
	}
}

func TestDetectorCatchesWholeRowSave(t *testing.T) {
	t.Parallel()
	badSrc := `package project
func (s *Service) UpdateProject() error {
	return s.db.Save(&proj).Error
}`
	got := checkWholeRowSaveInMethods("service.go", badSrc, map[string]bool{"UpdateProject": true})
	if len(got) != 1 {
		t.Fatalf("expected 1 violation from degradation fixture, got %d: %v", len(got), got)
	}
}

// ---------- Rule 4: MCP_BRIDGE_NEVER_SPENDS ----------

func TestBridgeMCPNeverRegistersSpendTools(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	path := filepath.Join(root, "internal", "bridge", "mcpserver.go")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read internal/bridge/mcpserver.go: %v", err)
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "internal/bridge/mcpserver.go", raw, 0)
	if err != nil {
		t.Fatalf("parse mcpserver.go: %v", err)
	}

	forbiddenTokens := []string{"approve_spend", "approve-spend", "confirm_spend", "reserve_credits"}
	var violations []string
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) < 2 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "AddTool" {
			return true
		}
		ast.Inspect(call.Args[1], func(kvNode ast.Node) bool {
			kv, ok := kvNode.(*ast.KeyValueExpr)
			if !ok {
				return true
			}
			k, ok := kv.Key.(*ast.Ident)
			if !ok || k.Name != "Name" {
				return true
			}
			lit, ok := kv.Value.(*ast.BasicLit)
			if !ok {
				return true
			}
			name := strings.ToLower(strings.Trim(lit.Value, `"`))
			for _, bad := range forbiddenTokens {
				if strings.Contains(name, bad) {
					pos := fset.Position(lit.Pos())
					violations = append(violations,
						"ARCH VIOLATION [MCP_BRIDGE_NEVER_SPENDS] "+pos.String()+"\n"+
							"  Found forbidden spend-approval tool `"+name+"` registered on MCP bridge.\n"+
							"  WHY: Spend confirmation is strictly restricted to browser web_session + CSRF (AGENTS.md Red Line #3).\n"+
							"  FIX: Remove spend-approval tools from MCP bridge and return workbench_approve_url instead.")
				}
			}
			return true
		})
		return true
	})
	if len(violations) > 0 {
		t.Fatalf("\n%s", strings.Join(violations, "\n\n"))
	}
}

// ---------- Rule 5: NO_EXTERNAL_REPO_COUPLING ----------

func TestNoExternalRepoReferencesInStandaloneRuntime(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)

	scanTargets := []struct {
		dir string
		ext string
	}{
		{filepath.Join(root, "internal"), ".go"},
		{filepath.Join(root, "cmd"), ".go"},
		{filepath.Join(root, "pkg"), ".go"},
		{filepath.Join(root, "workers", "studio_renderer"), ".py"},
	}

	// Reject absolute checkout paths without listing specific private repositories.
	drivePath := regexp.MustCompile(`\b[a-z]:[\\/]+[a-z_0-9][\w.-]*[\\/]`)

	var violations []string
	for _, target := range scanTargets {
		err := filepath.WalkDir(target.dir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() || !strings.HasSuffix(d.Name(), target.ext) {
				return nil
			}
			if strings.HasSuffix(d.Name(), "_test.go") || strings.HasPrefix(d.Name(), "test_") {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			lower := strings.ToLower(string(raw))
			rel, _ := filepath.Rel(root, path)
			// The built-in renderer probes platform fonts on Windows.
			lower = strings.ReplaceAll(lower, "c:\\windows\\fonts\\", "")
			for _, pat := range drivePath.FindAllString(lower, -1) {
				violations = append(violations,
					"ARCH VIOLATION [NO_EXTERNAL_REPO_COUPLING] "+filepath.ToSlash(rel)+"\n"+
						"  Found hardcoded external repository path `"+pat+"` in standalone runtime.\n"+
						"  WHY: Studio Hub v2 must remain 100% standalone with zero external repo coupling (AGENTS.md Red Line #1).\n"+
						"  FIX: Remove host path coupling; integrate optional external engines strictly via HTTP worker contract.")
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", target.dir, err)
		}
	}
	if len(violations) > 0 {
		t.Fatalf("\n%s", strings.Join(violations, "\n\n"))
	}
}

// ---------- Rule 6: AGENTS_MD_COMPACT_ROUTER ----------

func TestAgentsDocRemainsCompactRouter(t *testing.T) {
	t.Parallel()
	const maxRunes = 10000
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "AGENTS.md"))
	if err != nil {
		t.Fatalf("read AGENTS.md: %v", err)
	}
	n := utf8.RuneCount(raw)
	if n > maxRunes {
		t.Fatalf(
			"ARCH VIOLATION [AGENTS_MD_COMPACT_ROUTER] AGENTS.md\n"+
				"  AGENTS.md has %d runes (budget <= %d).\n"+
				"  WHY: Oversized root instruction files cause context rot and exceed agent truncation limits.\n"+
				"  FIX: Keep AGENTS.md as a compact router/red-lines map; move detailed specs to docs/CONTRACTS_*.md and changelogs to docs/history/.",
			n, maxRunes,
		)
	}
}

// ---------- Rule 7: NO_LATEST_IMAGE_TAG_IN_COMPOSE ----------

func checkComposeNoLatestImages(filename, content string) []string {
	var violations []string
	for idx, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.HasPrefix(line, "image:") {
			continue
		}
		val := strings.TrimSpace(strings.TrimPrefix(line, "image:"))
		if commentIdx := strings.Index(val, " #"); commentIdx >= 0 {
			val = strings.TrimSpace(val[:commentIdx])
		}
		val = strings.Trim(val, `"'`)
		lowerVal := strings.ToLower(val)
		if strings.HasSuffix(lowerVal, ":latest") || strings.Contains(lowerVal, ":latest}") {
			violations = append(violations,
				"ARCH VIOLATION [NO_LATEST_IMAGE_TAG_IN_COMPOSE] "+filename+":"+strings.TrimSpace(itoaSimple(idx+1))+"\n"+
					"  Found unpinned `:latest` image tag `"+val+"`.\n"+
					"  WHY: Mutable `:latest` tags cause silent drift and unrepeatable rollbacks in standalone deployments.\n"+
					"  FIX: Pin to an explicit release tag (default value may still allow env override, e.g. ${STUDIO_MINIO_IMAGE:-minio/minio:RELEASE...}).")
		}
	}
	return violations
}

func itoaSimple(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func TestStandaloneComposePinsImageTags(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	composePath := filepath.Join(root, "deploy", "docker-compose.standalone.yml")
	raw, err := os.ReadFile(composePath)
	if err != nil {
		t.Fatalf("read deploy/docker-compose.standalone.yml: %v", err)
	}
	violations := checkComposeNoLatestImages("deploy/docker-compose.standalone.yml", string(raw))
	if len(violations) > 0 {
		t.Fatalf("\n%s", strings.Join(violations, "\n\n"))
	}
}

func TestDetectorCatchesLatestImageInCompose(t *testing.T) {
	t.Parallel()
	badCompose := `services:
  postgres:
    image: postgres:16-alpine
  minio:
    image: minio/minio:latest
  extra:
    image: ${EXTRA_IMG:-example/app:latest}
`
	got := checkComposeNoLatestImages("docker-compose.standalone.yml", badCompose)
	if len(got) != 2 {
		t.Fatalf("expected 2 violations for :latest images, got %d: %v", len(got), got)
	}
	goodCompose := `services:
  postgres:
    image: postgres:16-alpine
  minio:
    image: ${STUDIO_MINIO_IMAGE:-minio/minio:RELEASE.2025-02-28T09-55-16Z}
`
	if gotGood := checkComposeNoLatestImages("docker-compose.standalone.yml", goodCompose); len(gotGood) != 0 {
		t.Fatalf("expected 0 violations for pinned images, got %v", gotGood)
	}
}
