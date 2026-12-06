/*
Copyright 2026 simplyzee.
*/

package v1alpha1

import (
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// The ToolApproval immutability rule names each field it fixes, since CEL
// can't iterate an object's fields. This fails when a field is added to
// ToolApprovalSpec without being added to the rule (or to the fields a
// person may set).
func TestToolApprovalRuleCoversEveryField(t *testing.T) {
	src, err := os.ReadFile("toolapproval_types.go")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`XValidation:rule="(self\.policy == oldSelf\.policy[^"]*)",message="only decision, reason, decidedBy and decidedAt can be changed"`).FindSubmatch(src)
	if m == nil {
		t.Fatal("immutability rule not found")
	}
	rule := string(m[1])
	settable := map[string]bool{"decision": true, "reason": true, "decidedBy": true, "decidedAt": true}
	typ := reflect.TypeOf(ToolApprovalSpec{})
	for i := 0; i < typ.NumField(); i++ {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		if settable[name] {
			if strings.Contains(rule, "self."+name+" ") {
				t.Errorf("%s may be set by a person, but the rule fixes it", name)
			}
			continue
		}
		if !strings.Contains(rule, "self."+name+" == oldSelf."+name) {
			t.Errorf("field %s is not in the immutability rule", name)
		}
	}
}
