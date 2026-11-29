package fhr

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// RendererMeta records a renderer bundle installed under ~/.forge/renderers.
type RendererMeta struct {
	ID     string `json:"id"`
	Build  string `json:"build"`
	Source string `json:"source"`
	Hash   string `json:"hash"`
}

// RenderersDir returns (and creates if needed) ~/.forge/renderers.
func RenderersDir() (string, error) {
	d, err := forgeDir()
	if err != nil {
		return "", err
	}
	p := filepath.Join(d, "renderers")
	return p, os.MkdirAll(p, 0755)
}

func rendererFileName(handlerID string) string { return handlerID + ".js" }

// A renderer bundle may lazy-import sibling chunks, published beside it as
// renderer-<h>-<chunk>.js. The bundle imports its 3D chunk (gltf-scene's
// three.js viewport), and the 3D chunk imports a decoder only for a file that
// needs one: KTX2 textures and Draco geometry, the two compressions a
// browser-ready glTF ships with (FHR#136). They're installed with the bundle,
// as <h>-<chunk>.js, so `forge diff --web` serves them as siblings and still
// works offline once installed.
const chunk3D = "3d"

// decoderChunks are the 3D chunk's own lazy siblings, so they're only fetched
// for a renderer that has a 3D chunk.
var decoderChunks = []string{"ktx2", "draco"}

func rendererChunkFileName(handlerID, chunk string) string { return handlerID + "-" + chunk + ".js" }

// chunkURL derives a sibling chunk's URL from a renderer asset URL by the
// published naming convention: renderer-<h>.js → renderer-<h>-<chunk>.js.
func chunkURL(rendererURL, chunk string) string {
	return strings.TrimSuffix(rendererURL, ".js") + "-" + chunk + ".js"
}

// fetchChunk installs one lazy chunk, best-effort: a 404 means the release has
// no such chunk. Any failure clears a stale copy from a prior release, which
// would otherwise be served beside a bundle it wasn't built with.
func fetchChunk(rendererURL, renderersDir, handlerID, chunk string) bool {
	path := filepath.Join(renderersDir, rendererChunkFileName(handlerID, chunk))
	if _, err := downloadFile(chunkURL(rendererURL, chunk), path); err != nil {
		_ = os.Remove(path)
		return false
	}
	return true
}

// DownloadRenderer downloads a handler's renderer bundle from the manifest and
// installs it under ~/.forge/renderers. Returns the path to the installed bundle.
func DownloadRenderer(m *FHRManifest, handlerID, sourceURL string) (string, error) {
	renderersDir, err := RenderersDir()
	if err != nil {
		return "", err
	}
	assetURL, err := m.RendererAssetURL(handlerID)
	if err != nil {
		return "", err
	}

	bundlePath := filepath.Join(renderersDir, rendererFileName(handlerID))
	fmt.Fprintf(os.Stderr, "Downloading renderer for %s...\n", handlerID)
	hash, err := downloadFile(assetURL, bundlePath)
	if err != nil {
		return "", fmt.Errorf("downloading renderer for %s: %w", handlerID, err)
	}

	build := ""
	for _, entry := range m.Formats {
		if entry.Handler == handlerID {
			build = entry.Build
			break
		}
	}
	meta := RendererMeta{ID: handlerID, Build: build, Source: sourceURL, Hash: hash}
	if data, err := json.MarshalIndent(meta, "", "  "); err == nil {
		_ = os.WriteFile(bundlePath+".json", data, 0644)
	}

	// Best-effort, like the chunks themselves: a renderer without them still
	// draws its change list.
	has3D := fetchChunk(assetURL, renderersDir, handlerID, chunk3D)
	for _, chunk := range decoderChunks {
		if !has3D || !fetchChunk(assetURL, renderersDir, handlerID, chunk) {
			_ = os.Remove(filepath.Join(renderersDir, rendererChunkFileName(handlerID, chunk)))
		}
	}

	return bundlePath, nil
}

// InstalledRendererChunks lists an installed renderer's lazy chunks: the name
// its bundle imports each by (renderer-gltf-scene-3d.js) → the installed file.
// Empty for a renderer with none.
func InstalledRendererChunks(handlerID string) map[string]string {
	renderersDir, err := RenderersDir()
	if err != nil {
		return nil
	}
	chunks := map[string]string{}
	for _, chunk := range append([]string{chunk3D}, decoderChunks...) {
		p := filepath.Join(renderersDir, rendererChunkFileName(handlerID, chunk))
		if _, err := os.Stat(p); err == nil {
			chunks["renderer-"+handlerID+"-"+chunk+".js"] = p
		}
	}
	return chunks
}

// InstalledRenderer returns the path to an installed renderer bundle, or "" if absent.
func InstalledRenderer(handlerID string) string {
	renderersDir, err := RenderersDir()
	if err != nil {
		return ""
	}
	p := filepath.Join(renderersDir, rendererFileName(handlerID))
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	return p
}

// InstalledRendererBuild returns the build SHA recorded for an installed
// renderer bundle, or "" if not installed.
func InstalledRendererBuild(handlerID string) string {
	renderersDir, err := RenderersDir()
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(renderersDir, rendererFileName(handlerID)+".json"))
	if err != nil {
		return ""
	}
	var meta RendererMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return ""
	}
	return meta.Build
}
