package getter_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gogetter "github.com/hashicorp/go-getter/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tgcas "github.com/gruntwork-io/terragrunt/internal/cas"
	"github.com/gruntwork-io/terragrunt/internal/getter"
	"github.com/gruntwork-io/terragrunt/internal/vexec"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
)

// TestCASGetter_SMBHonorsOffline fills the store from an SMB share, then
// checks that an offline run refuses a share directory, which has no key to
// look up, and links an archive pinned by a literal checksum from the store.
// Neither offline run may start smbclient.
func TestCASGetter_SMBHonorsOffline(t *testing.T) {
	t.Parallel()

	archive := makeTarGz(t, map[string]string{"main.tf": "# archived"})
	sum := sha256.Sum256(archive)

	testCases := []struct {
		name     string
		source   string
		wantFile string
		info     string
	}{
		{
			name:   "share directory",
			source: "smb::smb://user:fake-password@host/share/modules/vpc",
			info:   "attributes: D (10)\n",
		},
		{
			name: "archive pinned by a literal checksum",
			source: "smb::smb://user:fake-password@host/share/modules/vpc.tar.gz?checksum=sha256:" +
				hex.EncodeToString(sum[:]),
			info:     "attributes: A (20)\n",
			wantFile: "# archived",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			log := &commandLog{
				replies: map[string]vexec.Result{"smbclient -U user //host/share --directory": {
					Stdout: []byte(tc.info),
				}},
				onRun: func(inv *vexec.Invocation) {
					command := inv.Args[len(inv.Args)-1]

					if strings.HasPrefix(command, "prompt OFF") {
						assert.NoError(t, os.WriteFile(filepath.Join(inv.Dir, "main.tf"), []byte("# share"), 0o644))
					}

					if dst, ok := strings.CutPrefix(command, "get vpc.tar.gz "); ok {
						assert.NoError(t, os.WriteFile(dst, archive, 0o644))
					}
				},
			}

			v := venvtest.NewOSWithEmptyEnv().WithHandler(log.handler())
			storePath := filepath.Join(helpers.TmpDirWOSymlinks(t), "store")

			fetch := func(c *tgcas.CAS, dst string) error {
				g := getter.NewCASGetter(logger.CreateLogger(), c, v, &tgcas.CloneOptions{},
					getter.WithDefaultGenericDispatch())
				client := &gogetter.Client{Getters: []gogetter.Getter{g}}

				_, err := client.Get(t.Context(), &gogetter.Request{Src: tc.source, Dst: dst, GetMode: gogetter.ModeAny})

				return err
			}

			online, err := tgcas.New(venvtest.NewWithOSFS(), tgcas.WithStorePath(storePath), tgcas.WithProbeCache())
			require.NoError(t, err)
			require.NoError(t, fetch(online, filepath.Join(t.TempDir(), "online")))

			commands := len(log.argv())
			require.Positive(t, commands, "the online run must download from the share")

			offline, err := tgcas.New(venvtest.NewWithOSFS(), tgcas.WithStorePath(storePath), tgcas.WithOffline())
			require.NoError(t, err)

			dst := filepath.Join(t.TempDir(), "offline")
			err = fetch(offline, dst)

			assert.Len(t, log.argv(), commands, "the offline run must not start smbclient")

			if tc.wantFile != "" {
				require.NoError(t, err)
				assertFileContent(t, v.FS, filepath.Join(dst, "main.tf"), tc.wantFile)

				return
			}

			var unrecordable *tgcas.OfflineUnrecordableError

			require.ErrorAs(t, err, &unrecordable)
			assert.Contains(t, unrecordable.Source.String(), "host/share/modules/vpc")
			assert.NotContains(t, err.Error(), "fake-password")
			assert.NoFileExists(t, filepath.Join(dst, "main.tf"))
		})
	}
}
