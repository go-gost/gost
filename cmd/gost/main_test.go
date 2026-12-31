package main

import (
	"reflect"
	"testing"
)

func TestSplitWorkerArgs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want [][]string
	}{
		{"no separator", []string{"-L", "http://:8080"}, nil},
		{"two workers", []string{"-L", "http://:8080", "--", "-L", "http://:8081"},
			[][]string{{"-L", "http://:8080"}, {"-L", "http://:8081"}}},
		{"separator inside inline json value",
			[]string{"-C", `{"services":[{"name":"a -- b"}]}`, "--", "-L", "http://:8081"},
			[][]string{{"-C", `{"services":[{"name":"a -- b"}]}`}, {"-L", "http://:8081"}}},
		{"double space inside value kept as one argument",
			[]string{"-C", "my  config.yml", "--", "-L", "http://:8081"},
			[][]string{{"-C", "my  config.yml"}, {"-L", "http://:8081"}}},
		{"leading separator", []string{"--", "-L", "http://:8081"},
			[][]string{{"-L", "http://:8081"}}},
		{"trailing separator", []string{"-L", "http://:8080", "--"},
			[][]string{{"-L", "http://:8080"}}},
		{"repeated separator spawns no empty worker",
			[]string{"-L", "http://:8080", "--", "--", "-L", "http://:8081"},
			[][]string{{"-L", "http://:8080"}, {"-L", "http://:8081"}}},
		{"separator only", []string{"--"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := splitWorkerArgs(tt.args); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("splitWorkerArgs(%q) = %q, want %q", tt.args, got, tt.want)
			}
		})
	}
}
