package resolvers

import "testing"

func TestImportRowNormalize(t *testing.T) {
	row := importUserRow{Email: " Asha@Example.COM ", Name: " Asha ", Phone: " 1 "}
	if msg := row.normalize(); msg != "" || row.Email != "asha@example.com" || row.Role != "student" || row.Name != "Asha" || row.Phone != "1" {
		t.Errorf("normalize: %+v %q", row, msg)
	}
	for _, role := range []string{"student", "recruiter", "Admin "} {
		if msg := (&importUserRow{Email: "a@b.com", Role: role}).normalize(); msg != "" {
			t.Errorf("role %q refused: %s", role, msg)
		}
	}
	for _, bad := range []importUserRow{
		{Email: ""}, {Email: "nope"}, {Email: "a b@c.com"},
		{Email: "a@b.com", Name: "a\x00b"}, {Email: "a@b.com", Phone: "\x00"}, {Email: "a@b.com", CourseIDs: []string{"1", "\x00"}},
		{Email: "a@b.com", Role: "tpo"}, {Email: "a@b.com", Role: "candidate"}, {Email: "a@b.com", Role: "boss"},
	} {
		if msg := bad.normalize(); msg == "" {
			t.Errorf("%+v accepted", bad)
		}
	}
}
