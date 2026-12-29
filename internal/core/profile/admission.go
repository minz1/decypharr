package profile

import (
	"cmp"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
)

type Admission struct {
	ProfileName      string
	Category         string
	DownloadAction   DownloadAction
	DownloadUncached bool
	OwningArr        string
	Manual           bool
	DownloadDir      string
}

type AdmissionRequest struct {
	DownloadRoot     string
	GrabID           string
	Manual           bool
	DownloadAction   DownloadAction
	DownloadUncached *bool
}

func (p Profile) Admit(request AdmissionRequest) (Admission, error) {
	dir, err := DownloadDir(request.DownloadRoot, p.Category, request.GrabID)
	if err != nil {
		return Admission{}, fmt.Errorf("admit to profile %q: %w", p.Name, err)
	}
	admission := Admission{
		ProfileName: p.Name, Category: p.Category, Manual: request.Manual, DownloadDir: dir,
		DownloadAction: cmp.Or(request.DownloadAction, p.DownloadAction), DownloadUncached: p.DownloadUncached,
	}
	if request.DownloadUncached != nil {
		admission.DownloadUncached = *request.DownloadUncached
	}
	if p.Arr != nil && !request.Manual {
		admission.OwningArr = p.Name
	}
	if err = admission.Validate(request.GrabID); err != nil {
		return Admission{}, fmt.Errorf("admit to profile %q: %w", p.Name, err)
	}
	return admission, nil
}

func (a Admission) Validate(grabID string) error {
	var problems []error
	if a.ProfileName == "" {
		problems = append(problems, errors.New("no profile name"))
	}
	if !a.DownloadAction.Valid() {
		problems = append(problems,
			fmt.Errorf("download action %q is not symlink, download, strm or none", a.DownloadAction))
	}
	if a.Manual && a.OwningArr != "" {
		problems = append(problems, fmt.Errorf("a manual grab is owned by arr %q", a.OwningArr))
	}
	dir, err := DownloadDir(filepath.Dir(filepath.Dir(a.DownloadDir)), a.Category, grabID)
	switch {
	case err != nil:
		problems = append(problems, err)
	case dir != a.DownloadDir:
		problems = append(problems, fmt.Errorf("download directory %q does not end in %q",
			a.DownloadDir, filepath.Join(a.Category, grabID)))
	}
	return errors.Join(problems...)
}

func DownloadDir(downloadRoot, category, grabID string) (string, error) {
	root := filepath.Clean(downloadRoot)
	switch {
	case !filepath.IsAbs(downloadRoot) || strings.ContainsFunc(downloadRoot, unicode.IsControl):
		return "", fmt.Errorf("download root %q is not an absolute path", downloadRoot)
	case climbs(downloadRoot):
		return "", fmt.Errorf("download root %q climbs out of a directory", downloadRoot)
	case filepath.Dir(root) == root:
		return "", fmt.Errorf("download root %q is the whole filesystem", downloadRoot)
	case !directoryName(category):
		return "", fmt.Errorf("category %q does not name a download subdirectory", category)
	case !directoryName(grabID):
		return "", fmt.Errorf("grab id %q does not name a download subdirectory", grabID)
	}
	return filepath.Join(root, category, grabID), nil
}

func climbs(path string) bool {
	for element := range strings.SplitSeq(filepath.ToSlash(path), "/") {
		if element == ".." {
			return true
		}
	}
	return false
}
