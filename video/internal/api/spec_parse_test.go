package api_test

import "testing"

func TestSpecReaderSanity(t *testing.T) {
	s := loadSpec(t)
	ops := s.operations()
	if len(ops) != 107 { // getServerInfo is in both specs
		t.Fatalf("read %d operations", len(ops))
	}
	for _, op := range ops {
		if op.id == "" {
			t.Errorf("%s %s has no operationId", op.method, op.path)
		}
	}
	codes := s.problemCodes(t)
	for _, c := range []string{"invalid_request", "unauthenticated", "not_found", "rate_limited", "internal_error", "last_admin"} {
		if !codes[c] {
			t.Errorf("code %s not parsed", c)
		}
	}
	if sc := s.responseSchema(ops[0], "200"); ops[0].id == "" || (sc == nil && ops[0].method == "GET") {
		t.Logf("first op %s has no 200 schema", ops[0].id)
	}
	sch := s.resolve(map[string]any{"$ref": "#/components/schemas/ItemDetail"})
	if len(asList(sch["required"])) < 10 || asMap(sch["properties"])["versions"] == nil {
		t.Fatalf("ItemDetail parsed as %v", sch)
	}
}
