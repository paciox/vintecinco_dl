package main

import "testing"

func TestSkoolHasCourseAccess(t *testing.T) {
	for _, tc := range []struct {
		value interface{}
		want  bool
	}{
		{true, true}, {float64(1), true},
		{false, false}, {float64(0), false}, {nil, false}, {"1", false},
	} {
		if got := skoolHasCourseAccess(tc.value); got != tc.want {
			t.Errorf("skoolHasCourseAccess(%#v) = %t, want %t", tc.value, got, tc.want)
		}
	}
}

func TestSkoolParseGroups(t *testing.T) {
	groups := skoolParseGroups([]interface{}{
		map[string]interface{}{
			"name": "example-community",
			"metadata": map[string]interface{}{
				"display_name": "Example Community", "num_courses": float64(3),
			},
		},
		map[string]interface{}{"metadata": map[string]interface{}{}},
		map[string]interface{}{"name": "fallback"},
	})
	if len(groups) != 2 || groups[0].Name != "Example Community" ||
		groups[0].NumCourses != 3 || groups[1].Name != "fallback" {
		t.Fatalf("unexpected groups: %+v", groups)
	}
}
