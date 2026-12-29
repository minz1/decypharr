package migrate

import (
	"cmp"
	"path/filepath"
	"strings"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/utils"
)

const allFolder = "__all__"

func namings() []config.WebDavFolderNaming {
	return []config.WebDavFolderNaming{
		config.WebDavUseFileName, config.WebDavUseOriginalName, config.WebDavUseFileNameNoExt,
		config.WebDavUseOriginalNameNoExt, config.WebDavUseArrSubmittedName, config.WebdavUseHash,
	}
}

func servedFolder(naming config.WebDavFolderNaming, e *legacyEntry) string {
	hash := utils.PathElement(e.infoHash, "_")
	folder := e.name
	switch naming {
	case config.WebDavUseOriginalName:
		folder = e.originalFilename
	case config.WebDavUseFileNameNoExt:
		folder = utils.RemoveExtension(e.name)
	case config.WebDavUseOriginalNameNoExt:
		folder = utils.RemoveExtension(e.originalFilename)
	case config.WebDavUseArrSubmittedName:
		return utils.SafeFolderName(submittedName(e), hash)
	case config.WebdavUseHash:
		return hash
	case config.WebDavUseFileName:
	}
	return utils.PathElement(folder, hash)
}

func submittedName(e *legacyEntry) string {
	if e.magnet != "" {
		if name := utils.MagnetDisplayName(e.magnet); name != "" {
			return name
		}
	}
	if e.protocol == string(config.ProtocolNZB) {
		return cmp.Or(e.originalFilename, e.name)
	}
	return e.name
}

func cleanElement(name string) bool {
	return name != "." && filepath.IsLocal(name) && !strings.ContainsAny(name, "/\x00")
}

func cleanMountPath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && !strings.ContainsRune(path, 0)
}

func (d *draft) mount(naming config.WebDavFolderNaming) {
	e := d.found.entry
	d.folder = d.found.folder
	if d.folder == "" {
		d.folder = servedFolder(naming, e)
		if e.mountPath == "" {
			d.warnf("no served folder recorded; using %q", d.folder)
		}
	}
	switch {
	case e.mountPath != "" && !cleanMountPath(e.mountPath):
		d.blockf("stored mount path %q is not a clean absolute path", e.mountPath)
	case e.mountPath != "" && filepath.Base(e.mountPath) != d.folder:
		d.warnf("stored mount path %q does not end in the served folder %q", e.mountPath, d.folder)
	case e.mountPath == "" && !cleanElement(d.folder):
		d.blockf("served folder %q is not a safe folder name", d.folder)
	}
}
