package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestDeleteInstance(t *testing.T) {
	for _, exitCode := range []int{0, 1} {
		t.Run(fmt.Sprintf("exit_%d", exitCode), func(t *testing.T) {
			ctx := context.Background()
			st := newTestStore(t)
			if _, err := st.add(ctx, 42, "acme/widgets"); err != nil {
				t.Fatal(err)
			}

			dir := t.TempDir()
			argsPath := filepath.Join(dir, "args")
			t.Setenv("BREV_TEST_ARGS", argsPath)
			brev := filepath.Join(dir, "brev")
			script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > \"$BREV_TEST_ARGS\"\nexit %d\n", exitCode)
			if err := os.WriteFile(brev, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}

			s := &server{brev: brev, store: st}
			s.deleteInstance(ctx, 42)

			args, err := os.ReadFile(argsPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(args) != "delete\nbrev-job-42\n" {
				t.Errorf("brev arguments = %q, want delete and the exact instance name", args)
			}
			_, tracked, err := st.get(ctx, 42)
			if err != nil {
				t.Fatal(err)
			}
			if want := exitCode != 0; tracked != want {
				t.Errorf("instance tracked = %v, want %v", tracked, want)
			}
		})
	}
}
