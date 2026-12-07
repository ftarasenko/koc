package gitlabcli

import "testing"

func TestMigrateRepairsSchedule(t *testing.T) {
	src, _ := seedSource(t)
	dst := seedDestination(t)
	dst.FailScheduleVariables = 1
	if _, err := migrate(t, src, dst, migrateOptions{activateSchedules: true}); err == nil {
		t.Fatal("schedule variable failure was ignored")
	}
	dp := dst.Project("project_k/deployments/region-a")
	if len(dp.Schedules) != 1 || dp.Schedules[0].Active || len(dp.Schedules[0].Variables) != 0 {
		t.Fatalf("partially created schedules = %+v", dp.Schedules)
	}
	dp.Schedules[0].CronTimezone = "Asia/Tokyo"
	before := writes(dst)
	if _, err := migrate(t, src, dst, migrateOptions{verify: true}); err == nil {
		t.Fatal("verify accepted incomplete schedule")
	}
	if writes(dst) != before {
		t.Fatal("verify wrote schedule changes")
	}
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(dp.Schedules) != 1 || len(dp.Schedules[0].Variables) != 1 || dp.Schedules[0].Variables[0].Value != "dry" {
		t.Fatalf("schedules = %+v", dp.Schedules)
	}
	if dp.Schedules[0].CronTimezone != "UTC" {
		t.Fatalf("timezone = %q", dp.Schedules[0].CronTimezone)
	}
	dp.Schedules[0].Variables[0].Value = "wrong"
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if dp.Schedules[0].Variables[0].Value != "dry" {
		t.Fatal("schedule variable was not updated")
	}
	before = writes(dst)
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if writes(dst) != before {
		t.Fatal("converged schedule was written again")
	}
}

func TestMigrateScheduleActivation(t *testing.T) {
	src, _ := seedSource(t)
	dst := seedDestination(t)
	if _, err := migrate(t, src, dst, migrateOptions{activateSchedules: true}); err != nil {
		t.Fatal(err)
	}
	dp := dst.Project("project_k/deployments/region-a")
	if !dp.Schedules[0].Active || len(dp.Schedules[0].Variables) != 1 {
		t.Fatalf("schedule = %+v", dp.Schedules[0])
	}
	before := writes(dst)
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if !dp.Schedules[0].Active || writes(dst) != before {
		t.Fatal("rerun changed existing activation")
	}
}

func TestMigrateUpdatesMember(t *testing.T) {
	for _, tc := range []struct {
		name   string
		level  int
		expiry *string
	}{
		{"role", 30, strp("2030-01-01")},
		{"expiration", 40, strp("2031-02-01")},
		{"clear expiration", 40, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, sp := seedSource(t)
			dst := seedDestination(t)
			if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
				t.Fatal(err)
			}
			dp := dst.Project("project_k/deployments/region-a")
			sp.Members[0].AccessLevel = tc.level
			sp.Members[0].ExpiresAt = tc.expiry
			if _, err := migrate(t, src, dst, migrateOptions{verify: true}); err == nil {
				t.Fatal("verify accepted different membership")
			}
			if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
				t.Fatal(err)
			}
			if dp.Members[0].AccessLevel != tc.level || deref(dp.Members[0].ExpiresAt) != deref(tc.expiry) {
				t.Fatalf("member = %+v", dp.Members[0])
			}
			before := writes(dst)
			if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
				t.Fatal(err)
			}
			if writes(dst) != before {
				t.Fatal("converged member was written again")
			}
		})
	}
}
