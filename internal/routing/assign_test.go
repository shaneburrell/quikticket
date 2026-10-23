package routing

import "testing"

func TestAssignStrategy(t *testing.T) {
	cases := []struct {
		assign string
		group  string
		want   string
		run    bool
	}{
		{assign: "", group: "least_loaded", want: "keep", run: false},
		{assign: "keep", group: "lead", want: "keep", run: false},
		{assign: "group_strategy", group: "least_loaded", want: "least_loaded", run: true},
		{assign: "group_strategy", group: "manual", want: "keep", run: false},
		{assign: "group_strategy", group: "", want: "keep", run: false},
		{assign: "lead", group: "round_robin", want: "lead", run: true},
		{assign: "Least_Loaded", group: "", want: "least_loaded", run: true},
		{assign: "round_robin", group: "manual", want: "round_robin", run: true},
	}
	for _, tc := range cases {
		got, run := AssignStrategy(tc.assign, tc.group)
		if got != tc.want || run != tc.run {
			t.Fatalf("AssignStrategy(%q, %q) = %q, %v; want %q, %v", tc.assign, tc.group, got, run, tc.want, tc.run)
		}
	}
}

func TestAssigneeSet(t *testing.T) {
	blank := "  "
	id := "user-1"
	if AssigneeSet(nil) {
		t.Fatal("nil assignee is unset")
	}
	if AssigneeSet(&blank) {
		t.Fatal("blank assignee is unset")
	}
	if !AssigneeSet(&id) {
		t.Fatal("assignee id is set")
	}
}
