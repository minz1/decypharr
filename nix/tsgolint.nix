{
  lib,
  tsgolint,
  fetchFromGitHub,
}:

if lib.versionAtLeast tsgolint.version "7.0.2009" then
  tsgolint
else
  tsgolint.overrideAttrs (
    finalAttrs: old: {
      version = "7.0.2009";

      src = fetchFromGitHub {
        owner = "oxc-project";
        repo = "tsgolint";
        tag = "v${finalAttrs.version}";
        hash = "sha256-mxEWCiibzV739SvreULTvbSLpvLM/AW3jjlg6Vz3tjg=";
        fetchSubmodules = true;
      };

      patches = old.patches ++ [
        (finalAttrs.src + "/patches/0007-perf-batch-selected-file-declaration-diagnostics.patch")
      ];
    }
  )
