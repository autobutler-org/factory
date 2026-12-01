package github

import (
	"reflect"
	"testing"
)

func TestCloses(t *testing.T) {
	tests := []struct {
		body string
		want []string
	}{
		{"Closes #1", []string{"o/r#1"}},
		{"fixes: other/repo#12 and resolved #3, closes #3", []string{"other/repo#12", "o/r#3"}},
		{"FIXED #4", []string{"o/r#4"}},
		{"see #5; prefixes #6", nil},
		{"", nil},
	}
	for _, tc := range tests {
		if got := closes("o/r", tc.body); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("closes(%q) = %v, want %v", tc.body, got, tc.want)
		}
	}
}
