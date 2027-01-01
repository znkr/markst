// Copyright 2026 Florian Zenker (flo@znkr.io)
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package markst_test

import (
	"strings"
	"testing"

	"znkr.io/markst"
	"znkr.io/markst/name"
	"znkr.io/markst/value"
)

// frontMatter is the shape this API exists for: a document that hands data to
// the program presenting it, out of band from the content it renders.
const frontMatter = `#set document(title: "My Post", date: "2024-02-29")
#metadata("A short summary.") <summary>
#metadata(("go", "typst")) <tags>
#metadata(false) <draft>
#metadata("nobody asked") 

= Hello
Body text with #metadata(42) <inline> in the middle of it.
`

func TestQuery(t *testing.T) {
	doc, warnings, err := markst.Compile(t.Context(), []byte(frontMatter))
	if err != nil {
		t.Fatalf("Compile() = %v", err)
	}
	if len(warnings) > 0 {
		t.Errorf("Compile() warnings = %v, want none", warnings)
	}

	tests := []struct {
		label string
		want  value.Value
	}{
		{"summary", value.Str("A short summary.")},
		{"tags", &value.Array{Elems: []value.Value{value.Str("go"), value.Str("typst")}}},
		{"draft", value.Bool(false)},
		// Reached by descending into the paragraph it sits in, which is why
		// Query walks rather than reading a list off the root.
		{"inline", value.Int(42)},
	}
	for _, tt := range tests {
		got := markst.Query(doc, name.Make(tt.label))
		if len(got) != 1 {
			t.Errorf("Query(<%s>) = %v, want 1 match", tt.label, got)
			continue
		}
		if !value.Equal(got[0], tt.want) {
			t.Errorf("Query(<%s>)[0] = %v, want %v",
				tt.label, value.FormatValue(got[0]), value.FormatValue(tt.want))
		}
	}

	// A label nothing carries, and an unlabeled entry — which is in the
	// document but has no name to ask for it by.
	for _, label := range []string{"missing", "nobody asked"} {
		if got := markst.Query(doc, name.Make(label)); got != nil {
			t.Errorf("Query(<%s>) = %v, want nil", label, got)
		}
	}

	if got := markst.Query(nil, name.Make("summary")); got != nil {
		t.Errorf("Query(nil, …) = %v, want nil", got)
	}
	if got := markst.Query(&value.Index{}, name.Make("summary")); got != nil {
		t.Errorf("Query(&Index{}, …) = %v, want nil", got)
	}
}

// TestQueryDocumentOrder checks that repeated metadata labels compile without
// warnings and that Query returns all matching values in document order.
func TestQueryDocumentOrder(t *testing.T) {
	src := `#let chart(name) = [#metadata(name) <chart>]
#chart("first")

= Section

Text with #chart("second") inline.

#chart("third")
`
	doc, warnings, err := markst.Compile(t.Context(), []byte(src))
	if err != nil {
		t.Fatalf("Compile() = %v", err)
	}
	if len(warnings) > 0 {
		t.Fatalf("Compile() warnings = %v, want none", warnings)
	}
	got := markst.Query(doc, name.Make("chart"))
	want := []value.Value{value.Str("first"), value.Str("second"), value.Str("third")}
	if len(got) != len(want) {
		t.Fatalf("Query(<chart>) = %v, want %v", got, want)
	}
	for i := range want {
		if !value.Equal(got[i], want[i]) {
			t.Errorf("Query(<chart>)[%d] = %v, want %v",
				i, value.FormatValue(got[i]), value.FormatValue(want[i]))
		}
	}
}

// TestCompileWarningIsNotFailure guards the split Compile makes between a
// document that failed and one that merely has something to say: a warning
// must not come back as err, or callers would reject documents that are fine.
func TestCompileWarningIsNotFailure(t *testing.T) {
	doc, warnings, err := markst.Compile(t.Context(), []byte("= Hello <a> <b>\n"))
	if err != nil {
		t.Fatalf("Compile() = %v, want no error", err)
	}
	if len(warnings) == 0 {
		t.Fatal("Compile() warnings = none, want one about the second label")
	}
	if doc == nil || doc.Body == nil {
		t.Fatal("Compile() document is empty, want the heading")
	}
}

// TestCompileError checks the other half of that split.
func TestCompileError(t *testing.T) {
	_, _, err := markst.Compile(t.Context(), []byte("#metadata()\n"))
	if err == nil {
		t.Fatal("Compile() = nil, want an error for the missing argument")
	}
	if msg := err.Error(); !strings.Contains(msg, "missing argument") {
		t.Errorf("Compile() error = %q, want one about the missing argument", msg)
	}
}

// TestQueryFromIndex checks that a query answers the same off an index as off
// the document it was built from.
func TestQueryFromIndex(t *testing.T) {
	src := "#metadata(\"2024-02-29\") <published>\n\n= Title\n\n#metadata(1) <item>\n#metadata(2) <item>\n"
	var idx value.Index
	doc, warns, err := markst.Compile(t.Context(), []byte(src), markst.WithIndex(&idx))
	if err != nil {
		t.Fatalf("Compile() = %v", err)
	}
	if len(warns) > 0 {
		t.Errorf("Compile() warnings = %v, want none", warns)
	}
	for _, label := range []string{"published", "item", "missing"} {
		n := name.Make(label)
		want := markst.Query(doc, n)
		got := markst.Query(&idx, n)
		if len(got) != len(want) {
			t.Errorf("Query(index, %s) = %v, want %v", label, got, want)
			continue
		}
		for i := range want {
			if !value.Equal(got[i], want[i]) {
				t.Errorf("Query(index, %s)[%d] = %v, want %v", label, i, got[i], want[i])
			}
		}
	}
}

// TestCompileWithIndexCheckRefs verifies that reference resolution works the
// same when Compile builds a value.Index (walking the index rather than the
// document tree).
func TestCompileWithIndexCheckRefs(t *testing.T) {
	tests := []struct {
		name    string
		src     string
		wantErr string
	}{
		{
			name: "unique",
			src:  "= Heading <a>\n\nSee @a.\n",
		},
		{
			name:    "missing",
			src:     "See @missing.\n",
			wantErr: "does not exist in the document",
		},
		{
			name:    "duplicate",
			src:     "= One <dup>\n= Two <dup>\n\nSee @dup.\n",
			wantErr: "occurs multiple times in the document",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var idx value.Index
			_, _, err := markst.Compile(t.Context(), []byte(tt.src), markst.WithIndex(&idx))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Compile() = %v, want no error", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Compile() error = %v, want substring %q", err, tt.wantErr)
			}
		})
	}
}
