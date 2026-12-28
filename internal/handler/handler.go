package handler

import "errors"

// ErrNotSupported is returned by handlers that do not implement a given operation.
var ErrNotSupported = errors.New("not supported")

// Blob is raw file content.
type Blob []byte

// ChangeKind describes the nature of a semantic change.
type ChangeKind string

const (
	Added    ChangeKind = "added"
	Removed  ChangeKind = "removed"
	Modified ChangeKind = "modified"
)

// DiffChange is one semantic unit of change within a StructuredDiff.
type DiffChange struct {
	Path     string       `json:"path"`
	Kind     ChangeKind   `json:"kind"`
	Label    string       `json:"label,omitempty"`
	Before   any          `json:"before,omitempty"`
	After    any          `json:"after,omitempty"`
	Children []DiffChange `json:"children,omitempty"`
}

// StructuredDiff is the wire format returned by ForgeHandler.Diff.
type StructuredDiff struct {
	Version string       `json:"version"`
	Format  string       `json:"format"`
	Changes []DiffChange `json:"changes"`
}

// ConflictInfo describes semantic conflicts from a 3-way merge.
type ConflictInfo struct {
	Conflicts []SemanticConflict `json:"conflicts"`
}

// SemanticConflict is a single unresolvable conflict at a semantic path.
type SemanticConflict struct {
	Path   string `json:"path"`
	Ours   any    `json:"ours"`
	Theirs any    `json:"theirs"`
}

// ForgeHandler implements format-aware diff and merge for one file type.
type ForgeHandler interface {
	// Match returns true if this handler should process the given file path.
	Match(path string) bool

	// Diff produces a structured, semantic diff between two blobs.
	Diff(base, head Blob) (StructuredDiff, error)

	// Merge attempts a 3-way merge. Returns the merged blob on success, or
	// ConflictInfo describing which semantic units could not be reconciled.
	// Handlers that cannot merge return ErrNotSupported.
	Merge(base, ours, theirs Blob) (Blob, *ConflictInfo, error)
}

// Namer is an optional interface handlers may implement to expose their
// format identifier. Used by forge status and other display contexts.
type Namer interface {
	Format() string
}

// ConflictSidecar is written by forge merge-file alongside the merged file
// whenever semantic conflicts exist. forge mergetool reads it to drive the
// interactive conflict resolver.
type ConflictSidecar struct {
	Handler   string             `json:"handler"`
	Conflicts []SemanticConflict `json:"conflicts"`
	TheirsB64 string             `json:"theirs_blob"` // base64-encoded theirs blob
}

// ConflictApplier is an optional interface handlers may implement to support
// interactive conflict resolution in forge mergetool: for each conflict path in
// takePaths, take theirs instead of the ours the merge kept.
//
// A handler loaded from a binary offers it only when the binary declares
// `capabilities.applyChoices` and so answers the protocol's `apply-choices`
// call (FHR SPEC §7) — see ChoiceApplierProvider. Every caller keeps a route
// that works without it: the conflicts are listed for resolving by hand.
type ConflictApplier interface {
	ApplyChoices(merged, theirs Blob, takePaths []string) (Blob, error)
}

// ChoiceApplierProvider is implemented by handlers that can apply choices only
// sometimes — a subprocess handler whose binary may or may not declare it. The
// answer is asked for when needed, not at load: finding out costs the binary's
// `info` call, and only a conflicted merge ever needs it.
type ChoiceApplierProvider interface {
	ChoiceApplier() (ConflictApplier, bool)
}

// Previewer converts one blob into something a browser can draw — for a 3D
// format, a GLB whose node names are the names its diff's paths use (FHR SPEC
// §7 `preview`). forge diff --web hands it to the renderer as its previews.
type Previewer interface {
	PreviewMediaType() string
	Preview(blob Blob) (Blob, error)
}

// FileDiffer is implemented by handlers that can read both sides of a diff
// from files on disk rather than be handed their bytes (FHR protocol 1.1's
// `call`), so a large model is never held in forge's memory. TakesFiles says
// whether this one does: a subprocess handler knows only once its binary has
// answered `info`. Asked when needed, not at load.
type FileDiffer interface {
	TakesFiles() bool
	// DiffFiles compares the files at base and head; "" is a side that has no
	// such file, which the handler reads as empty.
	DiffFiles(base, head string) (StructuredDiff, error)
}

// FilePreviewer is a Previewer that reads its input from a file and writes the
// preview to another, for the same reason as FileDiffer.
type FilePreviewer interface {
	PreviewFile(in, out string) error
}

// PreviewerProvider is implemented by handlers that have a preview only
// sometimes — a subprocess handler whose binary may or may not declare one.
// Asked when needed, not at load.
type PreviewerProvider interface {
	Previewer() (Previewer, bool)
}

// Importer converts one blob of a handler's own format into a binary glTF —
// the pivot of the 3D family's transcoding (FHR SPEC §7 `import`). It is
// faithful: the scene the handler's diff sees, nothing dressed for display.
type Importer interface {
	Import(blob Blob) (Blob, error)
}

// Exporter writes a binary glTF out as one of the handler's formats (FHR SPEC
// §7 `export`). format is the target extension, which one handler may own
// several of (.gltf and .glb). Lossy exactly where the target format is.
type Exporter interface {
	Export(glb Blob, format string) (Blob, error)
}

// ImporterProvider and ExporterProvider are implemented by handlers that have
// the call only sometimes — a subprocess handler whose binary may or may not
// declare it. Asked when needed, not at load.
type ImporterProvider interface {
	Importer() (Importer, bool)
}

type ExporterProvider interface {
	Exporter() (Exporter, bool)
}
