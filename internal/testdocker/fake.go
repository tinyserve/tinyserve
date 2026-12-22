// Package testdocker provides an executable Docker double. It never contacts a daemon.
package testdocker

import (
	"os"
	"path/filepath"
	"testing"
)

const script = `#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_DOCKER_LOG"
case "$*" in
 *"config --format json"*)
  if [ -f "$FAKE_DOCKER_ROOT/config-warning" ]; then cat "$FAKE_DOCKER_ROOT/config-warning" >&2; fi
  if [ -f "$FAKE_DOCKER_ROOT/config" ]; then cat "$FAKE_DOCKER_ROOT/config"; elif [ -f "$PWD/fake-config.json" ]; then cat "$PWD/fake-config.json"; else printf '%s\n' '{"name":"tinyserve","services":{"keinemagie":{"image":"old-writer"},"other":{"image":"other"},"traefik":{"image":"proxy"}}}'; fi
  ;;
 "ps -a "*) if [ -f "$FAKE_DOCKER_ROOT/ids" ]; then cat "$FAKE_DOCKER_ROOT/ids"; fi ;;
 "volume ls "*) if [ -f "$FAKE_DOCKER_ROOT/volumes" ]; then cat "$FAKE_DOCKER_ROOT/volumes"; fi ;;
 "volume inspect "*) cat "$FAKE_DOCKER_ROOT/volume-info" ;;
 "inspect "*)
  if [ -f "$FAKE_DOCKER_ROOT/external-info" ]; then
   case "$*" in *'"service":'*) cat "$FAKE_DOCKER_ROOT/external-info"; exit;; esac
  fi
  cat "$FAKE_DOCKER_ROOT/mounts" ;;
 *"ps --format json"*) if [ -f "$FAKE_DOCKER_ROOT/ps" ]; then cat "$FAKE_DOCKER_ROOT/ps"; exit; fi; printf '%s\n' '[{"Service":"keinemagie","State":"exited","Health":"unhealthy"},{"Service":"other","State":"running"},{"Service":"traefik","State":"running"}]' ;;
 *" up "*|*" pull "*)
  if [ -n "$FAKE_PROJECT_DIR" ]; then
   [ "$PWD" -ef "$FAKE_PROJECT_DIR" ] && [ -z "$COMPOSE_REMOVE_ORPHANS$COMPOSE_FILE" ] || exit 92
   case " $* " in *" up "*) if [ "$FAKE_WAIT_UP" = 1 ]; then sleep 0.3; touch "$FAKE_DOCKER_ROOT/completed"; fi;; esac
   case " $* " in *" $FAKE_PROJECT_FAIL "*) echo private-diagnostic >&2; exit 1;; esac
   exit 0
  fi
  case " $* " in *" up "*) if [ "$FAKE_PARTIAL_UP" = 1 ]; then touch written; exit 1; fi;; esac
  case " $* " in *" --env-file /dev/null "*) ;; *) exit 93;; esac
  if [ -n "$FAKE_RETARGET_LINK" ]; then rm "$FAKE_RETARGET_LINK"; ln -s "$FAKE_RETARGET_DEST" "$FAKE_RETARGET_LINK"; fi
  prev=''
  for arg in "$@"; do
   if [ "$prev" = '-f' ]; then cp "$arg" "$FAKE_DOCKER_ROOT/snapshot.json" || exit 94; fi
   prev="$arg"
  done
  case " $* " in *" --no-deps "*|*" --remove-orphans "*|*" keinemagie "*) exit 91;; esac
  if [ -n "$COMPOSE_REMOVE_ORPHANS$COMPOSE_FILE" ]; then exit 92; fi
  ;;
 *) exit 0 ;;
esac
`

func Setup(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	// Exercise legacy command selection through the same executable double.
	if err := os.WriteFile(filepath.Join(dir, "docker-compose"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_DOCKER_ROOT", dir)
	t.Setenv("FAKE_DOCKER_LOG", filepath.Join(dir, "calls"))
	return dir
}
func Calls(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "calls"))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
