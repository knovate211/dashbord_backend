package resolvers

import (
	"reflect"
	"testing"
)

func TestAIStyleTells(t *testing.T) {
	ai := `def two_sum(nums, target):
    """Find two indices.

    Args:
        nums: list of ints
    Returns:
        indices
    """
    # Approach: use a hash map — one pass.
    # Time complexity: O(n)
    seen = {}
    for i, n in enumerate(nums):
        if target - n in seen:
            return [seen[target - n], i]
        seen[n] = i

# Example usage
print(two_sum([2, 7], 9))
`
	got := aiStyleTells(ai, "def two_sum(nums, target):\n    pass\n")
	want := []string{"complexity notes", "an “example usage” block", "step-by-step comments", "typographic dashes or arrows", "docstrings with Args/Returns"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tells = %v, want %v", got, want)
	}

	human := "def two_sum(nums, target):\n    d = {}\n    for i, n in enumerate(nums):\n        if target-n in d: return [d[target-n], i]\n        d[n] = i\n"
	if got := aiStyleTells(human, ""); len(got) != 0 {
		t.Fatalf("plain code flagged: %v", got)
	}

	// A tell already in the starter code is the author's, not the candidate's.
	starter := "// Example usage\n// Time complexity: O(n)\n"
	if got := aiStyleTells(starter+"int x;", starter); len(got) != 0 {
		t.Fatalf("starter tells counted: %v", got)
	}
}

func TestStripFences(t *testing.T) {
	cases := map[string]string{
		"x = 1":                 "x = 1",
		"```python\nx = 1\n```": "x = 1",
		"Here it is:\n```go\nfunc f(){}\n```\nDone": "func f(){}",
	}
	for in, want := range cases {
		if got := stripFences(in); got != want {
			t.Errorf("stripFences(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCleanCaptureReason(t *testing.T) {
	cases := map[string]string{
		"tab_blur":           "tab_blur",
		"":                   "interval",
		"CHEATER!!":          "interval",
		"fullscreen_exit<b>": "fullscreen_exitb",
	}
	for in, want := range cases {
		if got := cleanCaptureReason(in); got != want {
			t.Errorf("cleanCaptureReason(%q) = %q, want %q", in, got, want)
		}
	}
}
