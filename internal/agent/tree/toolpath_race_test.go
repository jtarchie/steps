package tree

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// write_file makes a new file's parents after checking where they lead, and a command in the same step can swap a directory for a link in between. Made by path, the parents then land wherever the link points; made through an os.Root they cannot. The racer makes the old behavior fail within a few hundred tries, and the outcome asserted does not depend on who wins.
func TestResolveWritePathMakesNoParentsThroughASwappedLink(t *testing.T) {
	t.Parallel()

	dir, outside := t.TempDir(), t.TempDir()
	mid, inside := filepath.Join(dir, "mid"), filepath.Join(dir, "inside")

	err := os.Mkdir(inside, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	var (
		wg   sync.WaitGroup
		stop = make(chan struct{})
	)

	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}

			_ = os.Remove(mid)
			_ = os.Symlink(inside, mid)
			_ = os.Remove(mid)
			_ = os.Symlink(outside, mid)
		}
	})

	deadline := time.Now().Add(2 * time.Second)
	for i := 0; time.Now().Before(deadline); i++ {
		_, _ = ResolveWritePath(dir, filepath.Join("mid", "made", "deeper", "file.txt"))

		_ = os.RemoveAll(filepath.Join(inside, "made"))

		_, err = os.Lstat(filepath.Join(outside, "made"))
		if err == nil {
			close(stop)
			wg.Wait()
			t.Fatalf("try %d made a directory outside the working directory, through a link swapped in after the check", i)
		}
	}

	close(stop)
	wg.Wait()
}
