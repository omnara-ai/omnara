package skills

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const sampleSkillMd = `---
name: pdf-tools
description: Extract text from PDFs and merge or split files.
---

# PDF Tools

When the user asks about PDFs, use scripts/extract.py to pull text.
`

func buildZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, body := range files {
		f, err := w.Create(name)
		require.NoError(t, err, "zip create %q", name)
		_, err = f.Write([]byte(body))
		require.NoError(t, err, "zip write %q", name)
	}
	require.NoError(t, w.Close(), "zip close")
	return buf.Bytes()
}

// buildZipWithSymlink builds a zip of regular files plus one symlink entry
// whose content is the link target, matching how zip tools store symlinks.
func buildZipWithSymlink(t *testing.T, files map[string]string, linkName, linkTarget string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, body := range files {
		f, err := w.Create(name)
		require.NoError(t, err, "zip create %q", name)
		_, err = f.Write([]byte(body))
		require.NoError(t, err, "zip write %q", name)
	}
	header := &zip.FileHeader{Name: linkName, Method: zip.Deflate}
	header.SetMode(os.ModeSymlink | 0o777)
	f, err := w.CreateHeader(header)
	require.NoError(t, err, "zip create symlink %q", linkName)
	_, err = f.Write([]byte(linkTarget))
	require.NoError(t, err, "zip write symlink %q", linkName)
	require.NoError(t, w.Close(), "zip close")
	return buf.Bytes()
}

func buildTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}
		if strings.HasSuffix(name, "/") {
			hdr.Typeflag = tar.TypeDir
			hdr.Size = 0
		}
		require.NoError(t, tw.WriteHeader(hdr), "tar header %q", name)
		if hdr.Typeflag == tar.TypeReg {
			_, err := tw.Write([]byte(body))
			require.NoError(t, err, "tar write %q", name)
		}
	}
	require.NoError(t, tw.Close(), "tar close")
	require.NoError(t, gz.Close(), "gzip close")
	return buf.Bytes()
}

func TestExtractMetadataZipHappyPath(t *testing.T) {
	raw := buildZip(t, map[string]string{
		"pdf-tools/SKILL.md":           sampleSkillMd,
		"pdf-tools/scripts/extract.py": "print('hi')\n",
	})
	meta, err := ExtractMetadata(FormatZip, raw)
	require.NoError(t, err, "ExtractMetadata")
	require.Equal(t, "pdf-tools", meta.Name, "name")
	require.Contains(t, meta.Description, "PDFs", "description: got %q", meta.Description)
	require.Contains(t, meta.SkillMd, "# PDF Tools", "SkillMd missing body")
	require.Equal(t, "pdf-tools", meta.RootDir, "root")
}

func TestExtractMetadataTarGzHappyPath(t *testing.T) {
	raw := buildTarGz(t, map[string]string{
		"pdf-tools/SKILL.md":           sampleSkillMd,
		"pdf-tools/scripts/extract.py": "print('hi')\n",
	})
	meta, err := ExtractMetadata(FormatTarGz, raw)
	require.NoError(t, err, "ExtractMetadata")
	require.Equal(t, "pdf-tools", meta.Name, "name")
}

func TestExtractMetadataRejectsInvalidLayouts(t *testing.T) {
	for name, test := range map[string]struct {
		files map[string]string
		want  string
	}{
		"two top-level directories": {
			files: map[string]string{"pdf-tools/SKILL.md": sampleSkillMd, "other/file.txt": "hi"},
			want:  "exactly one top-level directory",
		},
		"missing SKILL.md": {files: map[string]string{"pdf-tools/README.md": "hi"}, want: "missing SKILL.md"},
		"path traversal": {
			files: map[string]string{"pdf-tools/SKILL.md": sampleSkillMd, "pdf-tools/../../etc/passwd": "owned"},
			want:  "escapes top-level directory",
		},
		"name and directory mismatch": {
			files: map[string]string{"other-dir/SKILL.md": sampleSkillMd},
			want:  "must match the archive's top-level directory",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ExtractMetadata(FormatZip, buildZip(t, test.files))
			require.Error(t, err, "error")
			require.Contains(t, err.Error(), test.want, "error")
		})
	}
}

func TestExtractMetadataRejectsInvalidNameGrammar(t *testing.T) {
	for _, name := range []string{"PDF-Tools", "pdf_tools", "-pdf-tools", "pdf-tools-", "pdf--tools", "pdf tools"} {
		t.Run(name, func(t *testing.T) {
			body := "---\nname: " + name + "\ndescription: Extract text from PDFs.\n---\n\n# Skill\n"
			raw := buildZip(t, map[string]string{name + "/SKILL.md": body})
			_, err := ExtractMetadata(FormatZip, raw)
			require.Error(t, err, "expected name grammar error for %q", name)
			require.Contains(t, err.Error(), "lowercase alphanumeric", "expected name grammar error for %q", name)
		})
	}
}

func TestValidateNameLengthBoundary(t *testing.T) {
	require.NoError(t, ValidateName(strings.Repeat("a", MaxSkillNameChars)), "ValidateName at limit")
	require.Error(t, ValidateName(strings.Repeat("a", MaxSkillNameChars+1)), "ValidateName above limit succeeded")
}

func TestExtractMetadataRejectsOversizedDescription(t *testing.T) {
	body := "---\nname: pdf-tools\ndescription: " +
		strings.Repeat("x", MaxSkillDescriptionChars+1) +
		"\n---\n\n# Skill\n"
	raw := buildZip(t, map[string]string{"pdf-tools/SKILL.md": body})
	_, err := ExtractMetadata(FormatZip, raw)
	require.Error(t, err, "expected description length error")
	require.Contains(t, err.Error(), "description", "expected description length error")
}

func TestParseSkillMdFrontmatterSharedCases(t *testing.T) {
	body, err := os.ReadFile("../../testdata/skill-frontmatter-v1.json")
	require.NoError(t, err, "read cases")
	var cases []struct {
		SkillMd string  `json:"skill_md"`
		Name    *string `json:"name"`
	}
	require.NoError(t, json.Unmarshal(body, &cases), "decode cases")
	for _, tc := range cases {
		name, _, err := parseSkillMdFrontmatter(tc.SkillMd)
		switch {
		case tc.Name == nil && err == nil:
			t.Errorf("accepted %q as %q", tc.SkillMd, name)
		case tc.Name != nil && err != nil:
			t.Errorf("rejected %q: %v", tc.SkillMd, err)
		case tc.Name != nil && name != *tc.Name:
			t.Errorf("name for %q: got %q want %q", tc.SkillMd, name, *tc.Name)
		}
	}
}

func TestExtractMetadataRejectsZipSymlink(t *testing.T) {
	raw := buildZipWithSymlink(t, map[string]string{
		"pdf-tools/SKILL.md": sampleSkillMd,
	}, "pdf-tools/link", "/etc/passwd")
	_, err := ExtractMetadata(FormatZip, raw)
	require.Error(t, err, "expected symlink rejection")
	require.Contains(t, err.Error(), "symlink", "expected symlink rejection")
}

func TestExtractIntoZipRejectsSymlink(t *testing.T) {
	raw := buildZipWithSymlink(t, map[string]string{
		"pdf-tools/SKILL.md": sampleSkillMd,
	}, "pdf-tools/link", "/etc/passwd")
	dst := filepath.Join(t.TempDir(), "skill")
	err := ExtractInto(FormatZip, raw, dst)
	require.Error(t, err, "expected symlink rejection")
	require.Contains(t, err.Error(), "symlink", "expected symlink rejection")
	_, statErr := os.Stat(filepath.Join(dst, "link"))
	require.True(t, os.IsNotExist(statErr), "symlink entry must not be materialized; stat err = %v", statErr)
}

func TestExtractMetadataRejectsTooManyEntries(t *testing.T) {
	files := make(map[string]string, MaxArchiveEntries+8)
	files["skill/SKILL.md"] = sampleSkillMd
	for i := range MaxArchiveEntries {
		files[fmt.Sprintf("skill/f%05d.txt", i)] = "x"
	}
	raw := buildZip(t, files)
	_, err := ExtractMetadata(FormatZip, raw)
	require.ErrorIs(t, err, errExtractionLimitExceeded, "expected extraction-limit error, got %v", err)
}

func TestExtractMetadataRejectsOversizedExpandedFile(t *testing.T) {
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	skillMd, err := w.Create("skill/SKILL.md")
	require.NoError(t, err, "zip create SKILL.md")
	_, err = skillMd.Write([]byte(sampleSkillMd))
	require.NoError(t, err, "zip write SKILL.md")
	large, err := w.Create("skill/large.bin")
	require.NoError(t, err, "zip create large.bin")
	_, err = io.CopyN(large, zeroReader{}, int64(MaxExtractedFileBytes)+1)
	require.NoError(t, err, "zip write large.bin")
	require.NoError(t, w.Close(), "zip close")
	_, err = ExtractMetadata(FormatZip, buf.Bytes())
	require.ErrorIs(t, err, errExtractionLimitExceeded, "expected extraction-limit error, got %v", err)
}

func TestExtractMetadataDescriptionWithUnquotedColon(t *testing.T) {
	body := `---
name: pdf-tools
description: Use this skill when: the user asks about PDFs.
---
body`
	raw := buildZip(t, map[string]string{"pdf-tools/SKILL.md": body})
	meta, err := ExtractMetadata(FormatZip, raw)
	require.NoError(t, err, "ExtractMetadata")
	require.Contains(t, meta.Description, "PDFs", "description: %q", meta.Description)
}

func TestDetectFormat(t *testing.T) {
	zipBytes := buildZip(t, map[string]string{"pdf-tools/SKILL.md": sampleSkillMd})
	tgzBytes := buildTarGz(t, map[string]string{"pdf-tools/SKILL.md": sampleSkillMd})

	if f, ok := DetectFormat("skill.zip", nil); !ok || f != FormatZip {
		t.Fatalf("zip filename: got (%q,%v)", f, ok)
	}
	if f, ok := DetectFormat("skill.tar.gz", nil); !ok || f != FormatTarGz {
		t.Fatalf("tar.gz filename: got (%q,%v)", f, ok)
	}
	if f, ok := DetectFormat("skill.tgz", nil); !ok || f != FormatTarGz {
		t.Fatalf("tgz filename: got (%q,%v)", f, ok)
	}
	if f, ok := DetectFormat("", zipBytes); !ok || f != FormatZip {
		t.Fatalf("zip magic: got (%q,%v)", f, ok)
	}
	if f, ok := DetectFormat("", tgzBytes); !ok || f != FormatTarGz {
		t.Fatalf("tgz magic: got (%q,%v)", f, ok)
	}
}

func TestExtractIntoZip(t *testing.T) {
	raw := buildZip(t, map[string]string{
		"pdf-tools/SKILL.md":           sampleSkillMd,
		"pdf-tools/scripts/extract.py": "print('hi')\n",
	})
	dst := filepath.Join(t.TempDir(), "skill")
	require.NoError(t, ExtractInto(FormatZip, raw, dst), "ExtractInto")
	body, err := os.ReadFile(filepath.Join(dst, "SKILL.md"))
	require.NoError(t, err, "read SKILL.md")
	require.Contains(t, string(body), "PDF Tools", "SKILL.md body missing")
	_, err = os.Stat(filepath.Join(dst, "scripts/extract.py"))
	require.NoError(t, err, "scripts not extracted")
}

func TestExtractIntoTarGz(t *testing.T) {
	raw := buildTarGz(t, map[string]string{
		"pdf-tools/SKILL.md":           sampleSkillMd,
		"pdf-tools/scripts/extract.py": "print('hi')\n",
	})
	dst := filepath.Join(t.TempDir(), "skill")
	require.NoError(t, ExtractInto(FormatTarGz, raw, dst), "ExtractInto")
	_, err := os.Stat(filepath.Join(dst, "SKILL.md"))
	require.NoError(t, err, "SKILL.md not extracted")
}

func TestVerifyDigestMismatch(t *testing.T) {
	require.Error(t, VerifyDigest([]byte("hello"), "sha256:0000"), "expected digest mismatch")
}

func TestExtractionBudgetTotalCapTripsCopyBounded(t *testing.T) {
	budget := &extractionBudget{totalRemaining: 5}
	var out strings.Builder
	_, err := budget.copyBounded(&out, strings.NewReader("hello world"), "test/file")
	require.ErrorIs(t, err, errExtractionLimitExceeded, "expected limit-exceeded error, got %v", err)
	require.ErrorContains(t, err, "exceed", "error message missing 'exceed': %v", err)
}

func TestExtractionBudgetEntryCountCap(t *testing.T) {
	budget := newExtractionBudget()
	for i := range MaxArchiveEntries {
		require.NoError(t, budget.accountEntry("entry"), "entry %d: unexpected error", i)
	}
	if err := budget.accountEntry("overflow"); !errors.Is(err, errExtractionLimitExceeded) {
		t.Fatalf("expected limit-exceeded on entry %d, got %v", MaxArchiveEntries+1, err)
	}
}

func TestExtractIntoTarGzRejectsZipBomb(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	payloadSize := int64(MaxExtractedBytes) + 1024
	hdr := &tar.Header{Name: "skill/CANARY.bin", Mode: 0o644, Size: payloadSize, Typeflag: tar.TypeReg}
	require.NoError(t, tw.WriteHeader(hdr), "zip-bomb tar header")
	if _, err := io.CopyN(tw, &zeroReader{}, payloadSize); err != nil {
		t.Fatalf("zip-bomb tar write: %v", err)
	}
	require.NoError(t, tw.Close(), "zip-bomb tar close")
	require.NoError(t, gz.Close(), "zip-bomb gz close")
	dst := filepath.Join(t.TempDir(), "skill")
	err := ExtractInto(FormatTarGz, buf.Bytes(), dst)
	require.ErrorIs(t, err, errExtractionLimitExceeded, "expected extraction-limit error, got %v", err)
}

// TestExtractMetadataRejectsTarGzBomb proves the upload-time metadata walk
// rejects an oversized declared entry from its header instead of
// decompressing the payload while advancing to the next entry.
func TestExtractMetadataRejectsTarGzBomb(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	skillHdr := &tar.Header{
		Name:     "skill/SKILL.md",
		Mode:     0o644,
		Size:     int64(len(sampleSkillMd)),
		Typeflag: tar.TypeReg,
	}
	require.NoError(t, tw.WriteHeader(skillHdr), "tar header")
	if _, err := tw.Write([]byte(sampleSkillMd)); err != nil {
		t.Fatalf("tar write: %v", err)
	}
	payloadSize := int64(MaxExtractedBytes) + 1024
	hdr := &tar.Header{Name: "skill/BOMB.bin", Mode: 0o644, Size: payloadSize, Typeflag: tar.TypeReg}
	require.NoError(t, tw.WriteHeader(hdr), "bomb tar header")
	if _, err := io.CopyN(tw, &zeroReader{}, payloadSize); err != nil {
		t.Fatalf("bomb tar write: %v", err)
	}
	require.NoError(t, tw.Close(), "tar close")
	require.NoError(t, gz.Close(), "gz close")
	_, err := ExtractMetadata(FormatTarGz, buf.Bytes())
	require.ErrorIs(t, err, errExtractionLimitExceeded, "expected extraction-limit error, got %v", err)
}

func TestExtractMetadataRejectsTarGzTooManyEntries(t *testing.T) {
	files := make(map[string]string, MaxArchiveEntries+8)
	files["skill/SKILL.md"] = sampleSkillMd
	for i := range MaxArchiveEntries {
		files[fmt.Sprintf("skill/f%05d.txt", i)] = "x"
	}
	raw := buildTarGz(t, files)
	_, err := ExtractMetadata(FormatTarGz, raw)
	require.ErrorIs(t, err, errExtractionLimitExceeded, "expected extraction-limit error, got %v", err)
}

func TestExtractIntoZipRejectsTooManyEntries(t *testing.T) {
	files := make(map[string]string, MaxArchiveEntries+8)
	files["skill/SKILL.md"] = sampleSkillMd
	for i := range MaxArchiveEntries {
		files[fmt.Sprintf("skill/f%05d.txt", i)] = "x"
	}
	raw := buildZip(t, files)
	dst := filepath.Join(t.TempDir(), "skill")
	err := ExtractInto(FormatZip, raw, dst)
	require.ErrorIs(t, err, errExtractionLimitExceeded, "expected extraction-limit error, got %v", err)
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func TestExtractMetadataIgnoresMacOSMetadata(t *testing.T) {
	raw := buildZip(t, map[string]string{
		"pdf-tools/SKILL.md":                      sampleSkillMd,
		"pdf-tools/.DS_Store":                     "junk",
		"pdf-tools/scripts/extract.py":            "print('hi')\n",
		"__MACOSX/._pdf-tools":                    "junk",
		"__MACOSX/pdf-tools/._SKILL.md":           "junk",
		"__MACOSX/pdf-tools/scripts/._extract.py": "junk",
	})
	meta, err := ExtractMetadata(FormatZip, raw)
	require.NoError(t, err, "ExtractMetadata")
	require.Equal(t, "pdf-tools", meta.RootDir, "RootDir")
	var paths []string
	for _, f := range meta.Files {
		paths = append(paths, f.Path)
	}
	want := []string{"SKILL.md", "scripts/extract.py"}
	require.True(t, slices.Equal(paths, want), "Files = %v, want %v", paths, want)
	dst := filepath.Join(t.TempDir(), "skill")
	require.NoError(t, ExtractInto(FormatZip, raw, dst), "ExtractInto")
	for _, rel := range []string{".DS_Store", "../__MACOSX"} {
		_, err := os.Stat(filepath.Join(dst, rel))
		require.True(t, os.IsNotExist(err), "%s should not be extracted: %v", rel, err)
	}
	rewritten, err := ReplaceSkillMd(FormatZip, raw, sampleSkillMd)
	require.NoError(t, err, "ReplaceSkillMd")
	entries, err := readZipEntries(rewritten)
	require.NoError(t, err, "readZipEntries")
	require.Equal(t, 2, len(entries), "rewritten archive has")
}

func TestExtractMetadataTarGzIgnoresMacOSMetadata(t *testing.T) {
	raw := buildTarGz(t, map[string]string{
		"pdf-tools/SKILL.md":            sampleSkillMd,
		"pdf-tools/._SKILL.md":          "junk",
		"pdf-tools/.DS_Store":           "junk",
		"__MACOSX/pdf-tools/._SKILL.md": "junk",
	})
	_, err := ExtractMetadata(FormatTarGz, raw)
	require.NoError(t, err, "ExtractMetadata")
	dst := filepath.Join(t.TempDir(), "skill")
	require.NoError(t, ExtractInto(FormatTarGz, raw, dst), "ExtractInto")
	_, err = os.Stat(filepath.Join(dst, "._SKILL.md"))
	require.True(t, os.IsNotExist(err), "._SKILL.md should not be extracted: %v", err)
}

func buildTarGzBomb(t *testing.T, name string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	payloadSize := int64(MaxExtractedBytes) + 1024
	hdr := &tar.Header{Name: name, Mode: 0o644, Size: payloadSize, Typeflag: tar.TypeReg}
	require.NoError(t, tw.WriteHeader(hdr), "bomb tar header")
	_, err := io.CopyN(tw, &zeroReader{}, payloadSize)
	require.NoError(t, err, "bomb tar write")
	require.NoError(t, tw.Close(), "bomb tar close")
	require.NoError(t, gz.Close(), "bomb gz close")
	return buf.Bytes()
}

func TestTarGzMacOSMetadataBombIsRejected(t *testing.T) {
	raw := buildTarGzBomb(t, "__MACOSX/pdf-tools/._SKILL.md")
	_, err := ExtractMetadata(FormatTarGz, raw)
	require.ErrorIs(t, err, errExtractionLimitExceeded, "ExtractMetadata: expected extraction-limit error, got %v", err)
	dst := filepath.Join(t.TempDir(), "skill")
	require.ErrorIs(t, ExtractInto(FormatTarGz, raw, dst), errExtractionLimitExceeded,
		"ExtractInto: expected extraction-limit error")
	_, err = ReplaceSkillMd(FormatTarGz, raw, sampleSkillMd)
	require.ErrorIs(t, err, errExtractionLimitExceeded, "ReplaceSkillMd: expected extraction-limit error, got %v", err)
}

func TestSkillExtractionConfinesWritesToDestination(t *testing.T) {
	for format, build := range map[ArchiveFormat]func(*testing.T, map[string]string) []byte{
		FormatZip: buildZip, FormatTarGz: buildTarGz,
	} {
		t.Run(string(format), func(t *testing.T) {
			outside := t.TempDir()
			dir := t.TempDir()
			dst, err := os.OpenRoot(dir)
			require.NoError(t, err)
			defer func() { _ = dst.Close() }()
			require.NoError(t, os.Symlink(outside, filepath.Join(dir, "scripts")))
			raw := build(t, map[string]string{"pdf-tools/scripts/run": "body"})
			switch format {
			case FormatZip:
				err = extractZip(raw, dst)
			case FormatTarGz:
				err = extractTarGz(raw, dst)
			}
			require.Error(t, err)
			require.NoFileExists(t, filepath.Join(outside, "run"))
		})
	}
}

func TestSkillArchiveRejectsParentSegmentsBeforeCleaning(t *testing.T) {
	for format, build := range map[ArchiveFormat]func(*testing.T, map[string]string) []byte{
		FormatZip: buildZip, FormatTarGz: buildTarGz,
	} {
		t.Run(string(format), func(t *testing.T) {
			raw := build(t, map[string]string{"pdf-tools/sub/../SKILL.md": sampleSkillMd})
			_, err := ExtractMetadata(format, raw)
			require.ErrorContains(t, err, "escapes top-level directory")
			require.ErrorContains(t, ExtractInto(format, raw, t.TempDir()), "escapes top-level directory")
		})
	}
}

func TestSkillArchiveRejectsDuplicateFiles(t *testing.T) {
	for format, build := range map[ArchiveFormat]func(*testing.T, map[string]string) []byte{
		FormatZip: buildZip, FormatTarGz: buildTarGz,
	} {
		t.Run(string(format), func(t *testing.T) {
			raw := build(t, map[string]string{
				"pdf-tools/SKILL.md":      sampleSkillMd,
				"pdf-tools/scripts/run":   "first",
				"./pdf-tools/scripts/run": "second",
			})
			_, err := ExtractMetadata(format, raw)
			require.ErrorContains(t, err, "duplicate file")
			require.ErrorIs(t, ExtractInto(format, raw, t.TempDir()), os.ErrExist)
		})
	}
}

func TestSkillArchiveRejectsInvalidEntryNames(t *testing.T) {
	for _, name := range []string{"caf\x82.txt", "bad\xff/", "bad\x00name", "bad\x00dir/"} {
		t.Run(fmt.Sprintf("%q", name), func(t *testing.T) {
			raw := buildZip(t, map[string]string{
				"pdf-tools/SKILL.md": sampleSkillMd,
				"pdf-tools/" + name:  "",
			})
			_, err := ExtractMetadata(FormatZip, raw)
			require.ErrorContains(t, err, "valid UTF-8 without NUL")
			require.ErrorContains(t, ExtractInto(FormatZip, raw, t.TempDir()), "valid UTF-8 without NUL")
		})
	}
}

func TestSkillArchivePathConflicts(t *testing.T) {
	skill := archiveEntry{Path: "pdf-tools/SKILL.md", Content: []byte(sampleSkillMd)}
	file := archiveEntry{Path: "pdf-tools/scripts"}
	dir := archiveEntry{Path: "pdf-tools/scripts", IsDir: true}
	child := archiveEntry{Path: "pdf-tools/scripts/bin/run"}
	subdir := archiveEntry{Path: "pdf-tools/scripts/bin", IsDir: true}
	sibling := archiveEntry{Path: "pdf-tools/scripts.txt"}
	for _, other := range []archiveEntry{dir, child, subdir} {
		for _, entries := range [][]archiveEntry{{skill, file, sibling, other}, {skill, other, sibling, file}} {
			_, err := validateAndExtract(FormatZip, entries)
			require.ErrorContains(t, err, "both a file and a directory")
		}
	}
	meta, err := validateAndExtract(FormatZip, []archiveEntry{dir, skill, child, dir, sibling, subdir})
	require.NoError(t, err)
	require.Equal(t, []FileEntry{{Path: "SKILL.md"}, {Path: "scripts.txt"}, {Path: "scripts/bin/run"}}, meta.Files)
}
