package remotesync

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/agentsview/internal/parser"
)

type PreparedFleetFile struct {
	Entry ManifestEntry
	Path  string
}

// PrepareFleetFile returns a temporary projected file when required. Its
// original path and timestamp still identify it in the mirror.
func PrepareFleetFile(ctx context.Context, dir string, entry ManifestEntry, agent parser.AgentType) (PreparedFleetFile, error) {
	result := PreparedFleetFile{Entry: entry, Path: entry.Path}
	compressed := strings.HasSuffix(entry.Path, ".jsonl.zst")
	if !parser.FleetProjectsImages(agent) ||
		(filepath.Base(entry.Path) == "session_index.jsonl" || !compressed && !strings.HasSuffix(entry.Path, ".jsonl")) {
		return result, nil
	}
	out, err := os.CreateTemp(dir, "source-")
	if err != nil {
		return result, err
	}
	var writer io.Writer = ctxio.Writer{Context: ctx, Writer: out}
	var encoder *zstd.Encoder
	if compressed {
		encoder, err = NewZstdWriter(writer, zstd.SpeedDefault)
		if err == nil {
			writer = encoder
		}
	}
	if err == nil {
		err = parser.ProjectFleetLog(ctx, writer, entry.Path, agent)
	}
	if encoder != nil {
		err = errors.Join(err, encoder.Close())
	}
	info, statErr := out.Stat()
	err = errors.Join(err, statErr, out.Close())
	if err != nil {
		_ = os.Remove(out.Name())
		return result, err
	}
	original, err := os.Stat(entry.Path)
	if err != nil || original.Size() != entry.Size || original.ModTime().UnixNano() != entry.MtimeNS {
		_ = os.Remove(out.Name())
		return result, errors.New("source changed during image projection")
	}
	stamp := time.Unix(0, entry.MtimeNS)
	if err := os.Chtimes(out.Name(), stamp, stamp); err != nil {
		_ = os.Remove(out.Name())
		return result, err
	}
	result.Path = out.Name()
	result.Entry.Size = info.Size()
	return result, nil
}

func WritePreparedFleetFiles(ctx context.Context, w io.Writer, files []PreparedFleetFile) error {
	tw := tar.NewWriter(ctxio.Writer{Context: ctx, Writer: w})
	for _, file := range files {
		if err := writeFleetFile(tw, file.Entry.Path, file.Path, file.Entry.Size, time.Unix(0, file.Entry.MtimeNS)); err != nil {
			return err
		}
	}
	return tw.Close()
}

// Only source identity and mtime contribute tar metadata. Creation and access
// times vary between projections and would give a resumed upload a new digest.
func writeFleetFile(tw *tar.Writer, original, path string, size int64, mtime time.Time) error {
	name, err := FleetArchiveName(original)
	if err != nil {
		return err
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != size {
		return ErrFileNotAllowed
	}
	header := tar.Header{
		Name: name, Typeflag: tar.TypeReg, Mode: 0600,
		Size: size, ModTime: mtime, Format: tar.FormatPAX,
	}
	if err := tw.WriteHeader(&header); err != nil {
		return err
	}
	_, err = io.CopyN(tw, file, size)
	return err
}
