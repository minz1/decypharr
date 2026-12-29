{ config, lib, pkgs, ... }:

let
  cfg = config.services.decypharr;
  format = pkgs.formats.json { };
  configFile = format.generate "decypharr-config.json" cfg.settings;

  retiredSettings = lib.intersectLists (lib.attrNames cfg.settings) [
    "arrs"
    "categories"
    "category_download_actions"
    "default_download_action"
    "hearsay"
    "qbittorrent"
    "queue_cleanup"
  ];

  profileKeyVariable = name:
    let
      kept = lib.stringAsChars (c: if builtins.match "[A-Z0-9]" c == null then "_" else c) (lib.toUpper name);
    in
    "DECYPHARR_PROFILES__${kept}__API_KEY";

  derivedKeyProfiles = lib.groupBy (p: profileKeyVariable p.name)
    (lib.filter (p: (p.arr or null) != null && (p.arr.api_key_env or "") == "") (cfg.settings.profiles or [ ]));

  sharedKeyVariables = lib.filterAttrs (_: held: lib.length held > 1) derivedKeyProfiles;

  profileArr = lib.types.submodule {
    options = {
      type = lib.mkOption {
        type = lib.types.enum [ "sonarr" "radarr" "lidarr" "readarr" ];
        description = "Which Arr this is.";
      };
      host = lib.mkOption {
        type = lib.types.str;
        description = "Base URL of the Arr.";
        example = "http://localhost:8989";
      };
      apiKeyEnv = lib.mkOption {
        type = lib.types.str;
        default = "";
        description = ''
          Name of the environment variable that holds the Arr's API key. Leave
          it empty to set DECYPHARR_PROFILES__<NAME>__API_KEY in
          environmentFiles instead, where <NAME> is the profile name in upper
          case with every other character than A-Z and 0-9 turned into "_".
          That variable is not read when this option is set. Two profiles that
          leave this empty must not share a <NAME>.
        '';
        example = "SONARR_API_KEY";
      };
      autoFailBadReleases = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = "Blocklist a release that turns out bad in the Arr, which then searches for another one.";
      };
      importWebhook = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = "Accept the Arr's import webhook at /webhooks/arr/<profile name>.";
      };
    };
  };

  clientProfile = lib.types.submodule ({ config, ... }: {
    options = {
      name = lib.mkOption {
        type = lib.types.str;
        description = "Name of the profile.";
        example = "sonarr";
      };
      category = lib.mkOption {
        type = lib.types.str;
        default = config.name;
        defaultText = lib.literalExpression "name";
        description = "qBittorrent and SABnzbd category that selects this profile, and its folder under downloadFolder.";
      };
      downloadAction = lib.mkOption {
        type = lib.types.enum [ "symlink" "download" "strm" "none" ];
        default = "symlink";
        description = "What a finished download leaves in the download folder.";
      };
      downloadUncached = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = "Accept torrents the debrid provider has not cached yet.";
      };
      arr = lib.mkOption {
        type = lib.types.nullOr profileArr;
        default = null;
        description = "The Arr that sends downloads with this category, if any.";
      };
    };
  });

  profileSettings = p: {
    inherit (p) name category;
    download_action = p.downloadAction;
    download_uncached = p.downloadUncached;
  } // lib.optionalAttrs (p.arr != null) {
    arr = {
      inherit (p.arr) type host;
      auto_fail_bad_releases = p.arr.autoFailBadReleases;
      import_webhook = p.arr.importWebhook;
    } // lib.optionalAttrs (p.arr.apiKeyEnv != "") { api_key_env = p.arr.apiKeyEnv; };
  };
in
{
  options.services.decypharr = {
    enable = lib.mkEnableOption "Decypharr debrid mock qBittorrent service";

    package = lib.mkOption {
      type = lib.types.package;
      description = "The decypharr package to use. Set automatically when importing via the flake's nixosModules.default.";
    };

    user = lib.mkOption {
      type = lib.types.str;
      default = "decypharr";
    };

    group = lib.mkOption {
      type = lib.types.str;
      default = "decypharr";
    };

    extraGroups = lib.mkOption {
      type = lib.types.listOf lib.types.str;
      default = [ ];
      description = "Extra groups for the decypharr user (e.g. 'media' for mount access).";
      example = [ "media" ];
    };

    mediaGroup = lib.mkOption {
      type = lib.types.str;
      default = "";
      description = ''
        If set, the download folder is created with sharedDirMode (setgid,
        group-writable by default) owned by this group rather than 0750
        decypharr:decypharr. Use when the download directory is shared with
        other services (e.g. sonarr, radarr) via a common media group.
      '';
      example = "media";
    };

    sharedDirMode = lib.mkOption {
      type = lib.types.strMatching "[0-7]{3,4}";
      default = "2770";
      description = ''
        Octal mode for directories decypharr creates in trees it shares with
        other services: download and symlink folders, the STRM export and
        mount points. The default gives the owning group full access, others
        none, and sets setgid so new files inherit the group. The service
        umask still applies. Maps to DECYPHARR_SHARED_DIR_MODE.
      '';
      example = "2775";
    };

    sharedFileMode = lib.mkOption {
      type = lib.types.strMatching "[0-7]{3,4}";
      default = "0660";
      description = ''
        Octal mode for files decypharr writes into those trees (downloaded
        files, .strm files and sidecars). The service umask still applies.
        Maps to DECYPHARR_SHARED_FILE_MODE.
      '';
      example = "0664";
    };

    configDir = lib.mkOption {
      type = lib.types.str;
      default = "/var/lib/decypharr";
      description = "Directory passed to --config. config.json, auth.json, and the data store live here.";
    };

    openFirewall = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = "Open the firewall for the decypharr port.";
    };

    tlsCaFile = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = ''
        PEM bundle of extra certificate authorities trusted for outgoing TLS
        (debrid, *arr, usenet), e.g. a LAN CA or a self-signed *arr
        certificate. Certificates are always verified. A usenet provider whose
        certificate names another host sets tls_server_name in its settings
        entry instead. Maps to DECYPHARR_TLS_CA_FILE.
      '';
      example = "/etc/ssl/lan-ca.pem";
    };

    environmentFiles = lib.mkOption {
      type = lib.types.listOf lib.types.path;
      default = [ ];
      description = ''
        Files containing secret environment variables loaded into the service.
        Use agenix or sops-nix to manage these. Variables follow the
        DECYPHARR_ prefix convention, e.g.:
          DECYPHARR_DEBRIDS__0__API_KEY=abc123
          DECYPHARR_PROFILES__SONARR__API_KEY=xyz
      '';
      example = [ "/run/secrets/decypharr.env" ];
    };

    authFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = ''
        Path to a pre-built auth.json file (e.g. a sops-nix or agenix secret).
        Must contain: {"username":"...","password":"<bcrypt hash>","api_token":"..."}
        The module installs it to configDir/auth.json before startup.
        If null, auth.json must already exist in configDir (written by the setup wizard).
      '';
      example = "config.sops.templates.decypharr-auth.path";
    };

    # -------------------------------------------------------------------------
    # Server
    # -------------------------------------------------------------------------

    port = lib.mkOption {
      type = lib.types.port;
      default = 8282;
      description = "Port decypharr listens on. Maps to DECYPHARR_PORT.";
    };

    bindAddress = lib.mkOption {
      type = lib.types.str;
      default = "";
      description = "Bind address (empty = all interfaces). Maps to DECYPHARR_BIND_ADDRESS.";
    };

    urlBase = lib.mkOption {
      type = lib.types.str;
      default = "/";
      description = "URL base path prefix for the web UI. Maps to DECYPHARR_URL_BASE.";
    };

    logLevel = lib.mkOption {
      type = lib.types.enum [ "debug" "info" "warn" "error" ];
      default = "info";
      description = "Log verbosity. Maps to DECYPHARR_LOG_LEVEL.";
    };

    useAuth = lib.mkOption {
      type = lib.types.bool;
      default = true;
      description = "Require authentication for the web UI. Maps to DECYPHARR_USE_AUTH.";
    };

    enableWebdavAuth = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = "Require authentication for WebDAV access. Maps to DECYPHARR_ENABLE_WEBDAV_AUTH.";
    };

    # -------------------------------------------------------------------------
    # Manager / downloads
    # -------------------------------------------------------------------------

    downloadFolder = lib.mkOption {
      type = lib.types.str;
      default = "/var/lib/decypharr/downloads";
      description = "Directory where decypharr writes category symlinks. Maps to DECYPHARR_DOWNLOAD_FOLDER.";
    };

    refreshInterval = lib.mkOption {
      type = lib.types.str;
      default = "30s";
      description = "Has no effect: every download is polled on its own schedule. Kept so existing configurations still evaluate; setting it logs a warning.";
    };

    maxDownloads = lib.mkOption {
      type = lib.types.int;
      default = 0;
      description = "How many files are copied into downloadFolder at the same time. 0 keeps max_active_downloads from the config (default 5); there is no unlimited setting. Maps to DECYPHARR_MAX_DOWNLOADS, which is set only for a positive value.";
    };

    skipPreCache = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = "Has no effect: decypharr does not pre-cache files. Kept so existing configurations still evaluate; setting it logs a warning.";
    };

    alwaysRmTrackerUrls = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = "Has no effect: decypharr has no tracker URL switch. Kept so existing configurations still evaluate; setting it logs a warning.";
    };

    retries = lib.mkOption {
      type = lib.types.int;
      default = 3;
      description = "Retry attempts before marking an entry bad. Maps to DECYPHARR_RETRIES.";
    };

    minFileSize = lib.mkOption {
      type = lib.types.str;
      default = "";
      description = "Ignore files smaller than this (e.g. '10MB'). Maps to DECYPHARR_MIN_FILE_SIZE.";
    };

    maxFileSize = lib.mkOption {
      type = lib.types.str;
      default = "";
      description = "Ignore files larger than this (e.g. '50GB'). Maps to DECYPHARR_MAX_FILE_SIZE.";
    };

    removeStalledAfter = lib.mkOption {
      type = lib.types.str;
      default = "";
      description = "Remove stalled downloads after this duration. Maps to DECYPHARR_REMOVE_STALLED_AFTER.";
    };

    nzbUserAgent = lib.mkOption {
      type = lib.types.str;
      default = "";
      description = "User-agent string for NZB download requests. Maps to DECYPHARR_NZB_USER_AGENT.";
    };

    fixNzbSizes = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = "Has no effect: decypharr has no NZB size repair. Kept so existing configurations still evaluate; setting it logs a warning.";
    };

    # -------------------------------------------------------------------------
    # Process / runtime
    # -------------------------------------------------------------------------

    umask = lib.mkOption {
      type = lib.types.str;
      default = "";
      description = "Process umask (e.g. '0002'). Maps to the UMASK env var (no DECYPHARR_ prefix).";
    };

    fuseBackend = lib.mkOption {
      type = lib.types.enum [ "hanwen" "cgo" ];
      default = "hanwen";
      description = "FUSE backend to use; \"cgo\" selects the cgofuse library. Maps to DFS_FUSE_BACKEND (no DECYPHARR_ prefix).";
    };

    enablePprof = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = "Enable the pprof debug HTTP server. Maps to ENABLE_PPROF (no DECYPHARR_ prefix).";
    };

    yencPureGo = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = "Has no effect: decypharr has no pure-Go yEnc switch. Kept so existing configurations still evaluate; setting it logs a warning.";
    };

    # -------------------------------------------------------------------------
    # DFS (FUSE) cache
    # -------------------------------------------------------------------------

    dfs = lib.mkOption {
      default = { };
      description = "DFS FUSE backend settings. All fields map to DECYPHARR_MOUNT__DFS__* env vars.";
      type = lib.types.submodule {
        options = {
          cacheDir = lib.mkOption {
            type = lib.types.str;
            default = "/var/cache/decypharr";
            description = "Sparse-file cache directory. Maps to DECYPHARR_MOUNT__DFS__CACHE_DIR.";
          };
          diskCacheSize = lib.mkOption {
            type = lib.types.str;
            default = "500MB";
            description = "Max disk space for the cache (e.g. '10GB'). Maps to DECYPHARR_MOUNT__DFS__DISK_CACHE_SIZE.";
          };
          cacheExpiry = lib.mkOption {
            type = lib.types.str;
            default = "24h";
            description = "Evict cached files unused for this long. Maps to DECYPHARR_MOUNT__DFS__CACHE_EXPIRY.";
          };
          cacheCleanupInterval = lib.mkOption {
            type = lib.types.str;
            default = "5m";
            description = "How often the eviction loop runs. Maps to DECYPHARR_MOUNT__DFS__CACHE_CLEANUP_INTERVAL.";
          };
          disableCache = lib.mkOption {
            type = lib.types.bool;
            default = false;
            description = "Stream all reads directly from debrid without writing to disk. Eliminates disk-full risk at the cost of no local cache hits. Maps to DECYPHARR_MOUNT__DFS__DISABLE_CACHE.";
          };
          chunkSize = lib.mkOption {
            type = lib.types.str;
            default = "8MB";
            description = "Download chunk size per HTTP request. Maps to DECYPHARR_MOUNT__DFS__CHUNK_SIZE.";
          };
          readAheadSize = lib.mkOption {
            type = lib.types.str;
            default = "128MB";
            description = "Prefetch window size ahead of read position. Maps to DECYPHARR_MOUNT__DFS__READ_AHEAD_SIZE.";
          };
          daemonTimeout = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "FUSE daemon idle timeout before exit. Maps to DECYPHARR_MOUNT__DFS__DAEMON_TIMEOUT.";
          };
          uid = lib.mkOption {
            type = lib.types.int;
            default = 0;
            description = "UID for files in the FUSE mount (0 = inherit from service user). Maps to DECYPHARR_MOUNT__DFS__UID.";
          };
          gid = lib.mkOption {
            type = lib.types.int;
            default = 0;
            description = "GID for files in the FUSE mount (0 = inherit from service group). Maps to DECYPHARR_MOUNT__DFS__GID.";
          };
          umask = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Umask for files in the FUSE mount (e.g. '0022'). Maps to DECYPHARR_MOUNT__DFS__UMASK.";
          };
        };
      };
    };

    # -------------------------------------------------------------------------
    # Usenet
    # -------------------------------------------------------------------------

    usenet = lib.mkOption {
      default = { };
      description = "Usenet global settings. All fields map to DECYPHARR_USENET__* env vars. Providers go in settings or environmentFiles.";
      type = lib.types.submodule {
        options = {
          maxConnections = lib.mkOption {
            type = lib.types.int;
            default = 0;
            description = "Max concurrent connections per file (0 = use default of 15). Maps to DECYPHARR_USENET__MAX_CONNECTIONS.";
          };
          readAhead = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Prefetch buffer size (e.g. '32MB'). Maps to DECYPHARR_USENET__READ_AHEAD.";
          };
          processingTimeout = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Timeout before marking an NZB bad (e.g. '15m'). Maps to DECYPHARR_USENET__PROCESSING_TIMEOUT.";
          };
          availabilitySamplePercent = lib.mkOption {
            type = lib.types.int;
            default = 0;
            description = "Has no effect: decypharr chooses the articles it checks. Kept so existing configurations still evaluate; setting it logs a warning.";
          };
          maxConcurrentNZB = lib.mkOption {
            type = lib.types.int;
            default = 0;
            description = "Has no effect: decypharr always reads two NZBs at a time. Kept so existing configurations still evaluate; setting it logs a warning.";
          };
          skipRepair = lib.mkOption {
            type = lib.types.bool;
            default = false;
            description = "Has no effect: decypharr does not run par2 repair. Kept so existing configurations still evaluate; setting it logs a warning.";
          };
          socketReadBuffer = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "TCP receive buffer per NNTP connection (e.g. '8MB'). Default 4MB. Maps to DECYPHARR_USENET__SOCKET_READ_BUFFER.";
          };
          socketWriteBuffer = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "TCP send buffer per NNTP connection (e.g. '2MB'). Default 1MB. Maps to DECYPHARR_USENET__SOCKET_WRITE_BUFFER.";
          };
          importAvailabilitySamplePercent = lib.mkOption {
            type = lib.types.int;
            default = 0;
            description = "Has no effect: decypharr chooses the articles it checks. Kept so existing configurations still evaluate; setting it logs a warning.";
          };
        };
      };
    };

    # -------------------------------------------------------------------------
    # Shares — read-only NFS/SMB exports of the catalog, and the on-disk
    # cache they can share in front of the debrid backend.
    # -------------------------------------------------------------------------

    nfs = lib.mkOption {
      default = { };
      description = "Read-only NFSv4 export of the catalog. All fields map to DECYPHARR_NFS__* env vars.";
      type = lib.types.submodule {
        options = {
          enabled = lib.mkOption {
            type = lib.types.bool;
            default = false;
            description = "Enable the NFSv4 server. A single listener — no mount service or portmapper. Maps to DECYPHARR_NFS__ENABLED.";
          };
          bindAddress = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Bind address for the NFS listener (empty = decypharr's bindAddress, else all interfaces). Maps to DECYPHARR_NFS__BIND_ADDRESS.";
          };
          port = lib.mkOption {
            type = lib.types.port;
            default = 20490;
            description = "NFSv4 listen port. Maps to DECYPHARR_NFS__PORT.";
          };
          allowedNetworks = lib.mkOption {
            type = lib.types.listOf lib.types.str;
            default = [ ];
            description = ''
              CIDR networks allowed to connect (empty = decypharr's private-range +
              loopback defaults). Maps to DECYPHARR_NFS__ALLOWED_NETWORKS (comma-separated).
            '';
            example = [ "10.0.0.0/8" "192.168.1.0/24" ];
          };
        };
      };
    };

    smb = lib.mkOption {
      default = { };
      description = "Read-only SMB2/SMB3 export of the catalog (experimental — no encryption, signed sessions only; trusted networks only). All fields map to DECYPHARR_SMB__* env vars.";
      type = lib.types.submodule {
        options = {
          enabled = lib.mkOption {
            type = lib.types.bool;
            default = false;
            description = "Enable the SMB server. Maps to DECYPHARR_SMB__ENABLED.";
          };
          bindAddress = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Bind address for the SMB listener (empty = decypharr's bindAddress, else all interfaces). Maps to DECYPHARR_SMB__BIND_ADDRESS.";
          };
          port = lib.mkOption {
            type = lib.types.port;
            default = 1445;
            description = "SMB listen port. Unprivileged default; map host 445 onto this in a container if needed. Maps to DECYPHARR_SMB__PORT.";
          };
          shareName = lib.mkOption {
            type = lib.types.str;
            default = "decypharr";
            description = "SMB share name clients see. Maps to DECYPHARR_SMB__SHARE_NAME.";
          };
          username = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "SMB username. The server grants no anonymous access. Maps to DECYPHARR_SMB__USERNAME. Prefer environmentFiles.";
          };
          password = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "SMB password. Maps to DECYPHARR_SMB__PASSWORD — set via environmentFiles instead of here to keep it out of the Nix store.";
          };
          requireSigning = lib.mkOption {
            type = lib.types.bool;
            default = false;
            description = "Refuse clients that will not sign. Off by default: mandatory signing costs real CPU at streaming bitrates. Maps to DECYPHARR_SMB__REQUIRE_SIGNING.";
          };
          allowedNetworks = lib.mkOption {
            type = lib.types.listOf lib.types.str;
            default = [ ];
            description = ''
              CIDR networks allowed to connect (empty = decypharr's private-range +
              loopback defaults). Maps to DECYPHARR_SMB__ALLOWED_NETWORKS (comma-separated).
            '';
            example = [ "10.0.0.0/8" ];
          };
        };
      };
    };

    shareCache = lib.mkOption {
      default = { };
      description = ''
        Optional on-disk read cache shared by the NFS and SMB servers (WebDAV
        streams straight through and never uses it). Off by default — it claims
        disk the operator did not ask for. All fields map to
        DECYPHARR_SHARE_CACHE__* env vars.
      '';
      type = lib.types.submodule {
        options = {
          enabled = lib.mkOption {
            type = lib.types.bool;
            default = false;
            description = "Turn the share cache on. Maps to DECYPHARR_SHARE_CACHE__ENABLED.";
          };
          dir = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Cache directory (empty = configDir/share-cache). Maps to DECYPHARR_SHARE_CACHE__DIR.";
          };
          maxSize = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Max cached content on disk, e.g. '20GB' (empty = 10GB). Maps to DECYPHARR_SHARE_CACHE__MAX_SIZE.";
          };
          maxAge = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Drop content nothing has read for this long, e.g. '24h' (empty = 24h). Maps to DECYPHARR_SHARE_CACHE__MAX_AGE.";
          };
          chunkSize = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Base backend fetch size, e.g. '4MB' (empty = 4MB). Maps to DECYPHARR_SHARE_CACHE__CHUNK_SIZE.";
          };
          readAhead = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Fetched beyond each read, e.g. '16MB' (empty = 16MB). Maps to DECYPHARR_SHARE_CACHE__READ_AHEAD.";
          };
        };
      };
    };

    # -------------------------------------------------------------------------
    # Rclone mount settings
    # Decypharr starts rclone as a subprocess and controls it via RC API.
    # These map to settings.mount.rclone in config.json.
    # -------------------------------------------------------------------------

    rclone = lib.mkOption {
      default = { };
      description = "Rclone mount settings. Only relevant when settings.mount.type = \"rclone\".";
      type = lib.types.submodule {
        options = {
          cacheDir = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Directory for rclone VFS cache files.";
          };
          vfsCacheMode = lib.mkOption {
            type = lib.types.enum [ "" "off" "minimal" "writes" "full" ];
            default = "off";
            description = "VFS cache mode. 'off' = direct streaming, no local cache.";
          };
          vfsCacheMaxAge = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Max age of objects in VFS cache (e.g. '1h'). Only used when vfsCacheMode != off.";
          };
          vfsCacheMaxSize = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Max size of VFS cache (e.g. '50G'). Only used when vfsCacheMode != off.";
          };
          vfsCachePollInterval = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "How often to poll VFS cache for stale objects (e.g. '1m').";
          };
          vfsCacheMinFreeSpace = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Minimum free space on the cache disk before evicting (e.g. '1G').";
          };
          vfsDiskSpaceTotal = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Total disk space available for VFS cache (e.g. '100G').";
          };
          vfsReadChunkSize = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Initial chunk size for VFS reads (e.g. '128M').";
          };
          vfsReadChunkSizeLimit = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Max chunk size for VFS reads (e.g. '1G'). Empty = no limit.";
          };
          vfsReadChunkStreams = lib.mkOption {
            type = lib.types.int;
            default = 0;
            description = "Number of parallel streams for chunk reads (0 = rclone default).";
          };
          vfsReadAhead = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Amount of data to read ahead (e.g. '128M').";
          };
          vfsFastFingerprint = lib.mkOption {
            type = lib.types.bool;
            default = false;
            description = "Use fast (but less accurate) fingerprinting for VFS cache.";
          };
          noModTime = lib.mkOption {
            type = lib.types.bool;
            default = false;
            description = "Don't read or write modification times.";
          };
          noChecksum = lib.mkOption {
            type = lib.types.bool;
            default = false;
            description = "Don't validate checksums on transfer.";
          };
          bufferSize = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "In-memory buffer size per open file (e.g. '16M'). 0 = disabled.";
          };
          bwLimit = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Bandwidth limit (e.g. '10M' or '10M:100M' for up:down).";
          };
          transfers = lib.mkOption {
            type = lib.types.int;
            default = 0;
            description = "Number of parallel file transfers (0 = rclone default of 4).";
          };
          asyncRead = lib.mkOption {
            type = lib.types.nullOr lib.types.bool;
            default = null;
            description = "Use asynchronous reads. null = rclone default.";
          };
          useMmap = lib.mkOption {
            type = lib.types.bool;
            default = false;
            description = "Use mmap allocator for buffers.";
          };
          attrTimeout = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Attribute cache timeout for the FUSE mount (e.g. '1s').";
          };
          dirCacheTime = lib.mkOption {
            type = lib.types.str;
            default = "5m";
            description = "How long to cache directory listings (e.g. '5m').";
          };
          uid = lib.mkOption {
            type = lib.types.int;
            default = 0;
            description = "UID for files in the rclone mount (0 = inherit from service user).";
          };
          gid = lib.mkOption {
            type = lib.types.int;
            default = 0;
            description = "GID for files in the rclone mount (0 = inherit from service group).";
          };
          umask = lib.mkOption {
            type = lib.types.str;
            default = "";
            description = "Umask for files in the rclone mount (e.g. '0022').";
          };
          logLevel = lib.mkOption {
            type = lib.types.enum [ "" "DEBUG" "INFO" "NOTICE" "ERROR" ];
            default = "";
            description = "Rclone log verbosity. Empty = rclone default (NOTICE).";
          };
        };
      };
    };

    # -------------------------------------------------------------------------
    # Client profiles
    # -------------------------------------------------------------------------

    profiles = lib.mkOption {
      type = lib.types.listOf clientProfile;
      default = [ ];
      description = ''
        Client profiles: one per qBittorrent and SABnzbd category. Written to
        settings.profiles. With none set, decypharr offers the categories
        sonarr and radarr with symlinks and no Arr connection.
      '';
      example = lib.literalExpression ''
        [
          {
            name = "sonarr";
            arr = {
              type = "sonarr";
              host = "http://localhost:8989";
              autoFailBadReleases = true;
              importWebhook = true;
            };
          }
          { name = "manual"; downloadAction = "download"; downloadUncached = true; }
        ]
      '';
    };

    # -------------------------------------------------------------------------
    # Full structured config (written to config.json)
    # Use this for debrids, usenet, mount type/path, and anything
    # not covered by the scalar options above.
    # Secret values (API keys, tokens) belong in environmentFiles.
    # -------------------------------------------------------------------------

    settings = lib.mkOption {
      type = format.type;
      default = { };
      description = ''
        Full decypharr config, serialised to config.json at service start.
        Scalar options above take precedence via env vars (they override config.json).

        Put structured config here: mount type, debrids list, usenet providers, repair and
        prune. Client profiles have their own option, services.decypharr.profiles.
        A usenet provider whose TLS certificate names a different host sets
        `tls_server_name` to that name; certificates are always verified.
        Do NOT put secrets here — they end up in the Nix store.
        Use environmentFiles for API keys and tokens.
      '';
      example = lib.literalExpression ''
        {
          mount = {
            type = "dfs";
            mount_path = "/mnt/decypharr";
          };
          debrids = [
            {
              provider = "realdebrid";
              name = "realdebrid";
              # api_key via environmentFiles: DECYPHARR_DEBRIDS__0__API_KEY=...
            }
          ];
          repair = {
            enabled = true;
            interval = "24h";
          };
        }
      '';
    };
  };

  config = lib.mkIf cfg.enable {
    warnings =
      lib.optional (cfg.usenet.maxConcurrentNZB != 0)
        "services.decypharr.usenet.maxConcurrentNZB has no effect: decypharr has no per-NZB processing limit."
      ++ lib.optional cfg.usenet.skipRepair
        "services.decypharr.usenet.skipRepair has no effect: decypharr does not run par2 repair."
      ++ lib.optional cfg.yencPureGo
        "services.decypharr.yencPureGo has no effect: decypharr has no pure-Go yEnc switch."
      ++ lib.optional (cfg.refreshInterval != "30s")
        "services.decypharr.refreshInterval has no effect: every download is polled on its own schedule."
      ++ lib.optional cfg.skipPreCache
        "services.decypharr.skipPreCache has no effect: decypharr does not pre-cache files."
      ++ lib.optional cfg.alwaysRmTrackerUrls
        "services.decypharr.alwaysRmTrackerUrls has no effect: decypharr has no tracker URL switch."
      ++ lib.optional cfg.fixNzbSizes
        "services.decypharr.fixNzbSizes has no effect: decypharr has no NZB size repair."
      ++ lib.optional (cfg.usenet.availabilitySamplePercent != 0)
        "services.decypharr.usenet.availabilitySamplePercent has no effect: decypharr chooses the articles it checks."
      ++ lib.optional (cfg.usenet.importAvailabilitySamplePercent != 0)
        "services.decypharr.usenet.importAvailabilitySamplePercent has no effect: decypharr chooses the articles it checks.";

    assertions = [
      {
        assertion = retiredSettings == [ ];
        message = ''
          services.decypharr.settings sets ${lib.concatStringsSep ", " retiredSettings}, which decypharr no longer reads.
          Describe each Arr and its category as an entry of services.decypharr.profiles.
        '';
      }
      {
        assertion = sharedKeyVariables == { };
        message = lib.concatStringsSep "\n" (lib.mapAttrsToList
          (variable: held: "services.decypharr.profiles: ${lib.concatMapStringsSep " and " (p: p.name) held} all read ${variable}; rename one or set its arr.apiKeyEnv.")
          sharedKeyVariables);
      }
    ];

    # Merge rclone submodule options into settings.mount.rclone so they land
    # in config.json without requiring the user to duplicate them in settings.
    services.decypharr.settings = lib.mkMerge [
      (let
        r = cfg.rclone;
        base = lib.filterAttrs (_: v: v != "" && v != false) {
          vfs_cache_mode       = r.vfsCacheMode;
          dir_cache_time       = r.dirCacheTime;
          cache_dir            = r.cacheDir;
          vfs_cache_max_age    = r.vfsCacheMaxAge;
          vfs_cache_max_size   = r.vfsCacheMaxSize;
          vfs_cache_poll_interval = r.vfsCachePollInterval;
          vfs_cache_min_free_space = r.vfsCacheMinFreeSpace;
          vfs_disk_space_total = r.vfsDiskSpaceTotal;
          vfs_read_chunk_size  = r.vfsReadChunkSize;
          vfs_read_chunk_size_limit = r.vfsReadChunkSizeLimit;
          vfs_read_ahead       = r.vfsReadAhead;
          buffer_size          = r.bufferSize;
          bw_limit             = r.bwLimit;
          attr_timeout         = r.attrTimeout;
          umask                = r.umask;
          log_level            = r.logLevel;
        }
        // lib.optionalAttrs (r.vfsReadChunkStreams != 0) { vfs_read_chunk_streams = r.vfsReadChunkStreams; }
        // lib.optionalAttrs (r.transfers != 0)          { transfers = r.transfers; }
        // lib.optionalAttrs (r.uid != 0)                { uid = r.uid; }
        // lib.optionalAttrs (r.gid != 0)                { gid = r.gid; }
        // lib.optionalAttrs r.vfsFastFingerprint        { vfs_fast_fingerprint = true; }
        // lib.optionalAttrs r.noModTime                 { no_modtime = true; }
        // lib.optionalAttrs r.noChecksum                { no_checksum = true; }
        // lib.optionalAttrs r.useMmap                   { use_mmap = true; }
        // lib.optionalAttrs (r.asyncRead != null)       { async_read = r.asyncRead; };
      in lib.optionalAttrs (base != { }) { mount.rclone = base; })
      (lib.mkIf (cfg.profiles != [ ]) { profiles = map profileSettings cfg.profiles; })
    ];

    boot.kernelModules = [ "fuse" ];
    programs.fuse.userAllowOther = true;

    users.users.${cfg.user} = {
      isSystemUser = true;
      group = cfg.group;
      extraGroups = cfg.extraGroups
        ++ lib.optional (cfg.mediaGroup != "") cfg.mediaGroup;
    };
    users.groups.${cfg.group} = { };

    systemd.tmpfiles.rules = [
      "d ${cfg.dfs.cacheDir} 0750 ${cfg.user} ${cfg.group} -"
      (if cfg.mediaGroup != ""
       then "d ${cfg.downloadFolder} ${cfg.sharedDirMode} ${cfg.user} ${cfg.mediaGroup} -"
       else "d ${cfg.downloadFolder} 0750 ${cfg.user} ${cfg.group} -")
    ];

    systemd.services.decypharr = {
      description = "Decypharr — debrid mock qBittorrent";
      after = [ "network.target" ];
      wantedBy = [ "multi-user.target" ];
      # Write settings to config.json before start (runs as root to reach StateDirectory).
      serviceConfig.ExecStartPre =
        [ "+${pkgs.coreutils}/bin/install -m 600 -o ${cfg.user} -g ${cfg.group} ${configFile} ${cfg.configDir}/config.json" ]
        ++ lib.optionals (cfg.authFile != null) [
          "+${pkgs.coreutils}/bin/install -m 600 -o ${cfg.user} -g ${cfg.group} ${cfg.authFile} ${cfg.configDir}/auth.json"
        ];

      # Scalar options override anything in settings via env vars.
      # filterAttrs drops empty strings so unset options don't clobber config.json defaults.
      environment = lib.filterAttrs (_: v: v != "") ({
        DECYPHARR_PORT                               = toString cfg.port;
        DECYPHARR_BIND_ADDRESS                       = cfg.bindAddress;
        DECYPHARR_URL_BASE                           = cfg.urlBase;
        DECYPHARR_LOG_LEVEL                          = cfg.logLevel;
        DECYPHARR_USE_AUTH                           = if cfg.useAuth then "true" else "false";
        DECYPHARR_ENABLE_WEBDAV_AUTH                 = if cfg.enableWebdavAuth then "true" else "false";
        DECYPHARR_DOWNLOAD_FOLDER                    = cfg.downloadFolder;
        DECYPHARR_RETRIES                            = toString cfg.retries;
        DECYPHARR_MIN_FILE_SIZE                      = cfg.minFileSize;
        DECYPHARR_MAX_FILE_SIZE                      = cfg.maxFileSize;
        DECYPHARR_REMOVE_STALLED_AFTER               = cfg.removeStalledAfter;
        DECYPHARR_NZB_USER_AGENT                     = cfg.nzbUserAgent;
        DECYPHARR_SHARED_DIR_MODE                    = cfg.sharedDirMode;
        DECYPHARR_SHARED_FILE_MODE                   = cfg.sharedFileMode;
        DECYPHARR_TLS_CA_FILE                        = if cfg.tlsCaFile == null then "" else cfg.tlsCaFile;
        DECYPHARR_MOUNT__DFS__DISABLE_CACHE          = if cfg.dfs.disableCache then "true" else "false";
        DECYPHARR_MOUNT__DFS__CACHE_DIR              = cfg.dfs.cacheDir;
        DECYPHARR_MOUNT__DFS__DISK_CACHE_SIZE        = cfg.dfs.diskCacheSize;
        DECYPHARR_MOUNT__DFS__CACHE_EXPIRY           = cfg.dfs.cacheExpiry;
        DECYPHARR_MOUNT__DFS__CACHE_CLEANUP_INTERVAL = cfg.dfs.cacheCleanupInterval;
        DECYPHARR_MOUNT__DFS__CHUNK_SIZE             = cfg.dfs.chunkSize;
        DECYPHARR_MOUNT__DFS__READ_AHEAD_SIZE        = cfg.dfs.readAheadSize;
        DECYPHARR_MOUNT__DFS__DAEMON_TIMEOUT         = cfg.dfs.daemonTimeout;
        DECYPHARR_MOUNT__DFS__UMASK                  = cfg.dfs.umask;
      } // lib.optionalAttrs (cfg.maxDownloads > 0) {
        DECYPHARR_MAX_DOWNLOADS                      = toString cfg.maxDownloads;
      } // lib.optionalAttrs (cfg.dfs.uid != 0) {
        DECYPHARR_MOUNT__DFS__UID                    = toString cfg.dfs.uid;
      } // lib.optionalAttrs (cfg.dfs.gid != 0) {
        DECYPHARR_MOUNT__DFS__GID                    = toString cfg.dfs.gid;
      } // lib.optionalAttrs (cfg.usenet.maxConnections != 0) {
        DECYPHARR_USENET__MAX_CONNECTIONS            = toString cfg.usenet.maxConnections;
      } // lib.filterAttrs (_: v: v != "") {
        DECYPHARR_USENET__READ_AHEAD                 = cfg.usenet.readAhead;
        DECYPHARR_USENET__PROCESSING_TIMEOUT         = cfg.usenet.processingTimeout;
        DECYPHARR_USENET__SOCKET_READ_BUFFER         = cfg.usenet.socketReadBuffer;
        DECYPHARR_USENET__SOCKET_WRITE_BUFFER        = cfg.usenet.socketWriteBuffer;
        # No DECYPHARR_ prefix — these are read directly via os.Getenv in the binary.
        UMASK                                        = cfg.umask;
        DFS_FUSE_BACKEND                             = cfg.fuseBackend;
      } // {
        DECYPHARR_NFS__ENABLED                       = if cfg.nfs.enabled then "true" else "false";
        DECYPHARR_NFS__PORT                          = toString cfg.nfs.port;
        DECYPHARR_SMB__ENABLED                       = if cfg.smb.enabled then "true" else "false";
        DECYPHARR_SMB__PORT                          = toString cfg.smb.port;
        DECYPHARR_SHARE_CACHE__ENABLED               = if cfg.shareCache.enabled then "true" else "false";
      } // lib.filterAttrs (_: v: v != "") {
        DECYPHARR_NFS__BIND_ADDRESS                  = cfg.nfs.bindAddress;
        DECYPHARR_NFS__ALLOWED_NETWORKS              = lib.concatStringsSep "," cfg.nfs.allowedNetworks;
        DECYPHARR_SMB__BIND_ADDRESS                  = cfg.smb.bindAddress;
        DECYPHARR_SMB__SHARE_NAME                    = cfg.smb.shareName;
        DECYPHARR_SMB__USERNAME                      = cfg.smb.username;
        DECYPHARR_SMB__PASSWORD                      = cfg.smb.password;
        DECYPHARR_SMB__ALLOWED_NETWORKS              = lib.concatStringsSep "," cfg.smb.allowedNetworks;
        DECYPHARR_SHARE_CACHE__DIR                   = cfg.shareCache.dir;
        DECYPHARR_SHARE_CACHE__MAX_SIZE              = cfg.shareCache.maxSize;
        DECYPHARR_SHARE_CACHE__MAX_AGE               = cfg.shareCache.maxAge;
        DECYPHARR_SHARE_CACHE__CHUNK_SIZE             = cfg.shareCache.chunkSize;
        DECYPHARR_SHARE_CACHE__READ_AHEAD            = cfg.shareCache.readAhead;
      } // lib.optionalAttrs cfg.smb.requireSigning {
        DECYPHARR_SMB__REQUIRE_SIGNING               = "true";
      } // lib.optionalAttrs cfg.enablePprof {
        ENABLE_PPROF                                 = "1";
        # DECYPHARR_SECRET_KEY should be set via environmentFiles — it is a session secret.
      });

      serviceConfig = {
        ExecStart = "${cfg.package}/bin/decypharr --config ${cfg.configDir}";
        User = cfg.user;
        Group = cfg.group;
        WorkingDirectory = cfg.configDir;
        Restart = "on-failure";
        RestartSec = 5;
        TimeoutStopSec = 30;
        # decypharr stops rcd itself after the RC unmount; the cgroup must not signal it first.
        KillMode = "mixed";
        StateDirectory = "decypharr";
        EnvironmentFile = cfg.environmentFiles;

        # FUSE needs /dev/fuse and the mount/umount2 syscalls.
        DeviceAllow = [ "/dev/fuse rw" ];
        PrivateDevices = false;
        UMask = "0002";
        SystemCallFilter = [
          "@system-service"
          "mount"
          "umount2"
        ];
        RestrictAddressFamilies = "AF_INET AF_INET6 AF_UNIX";
        RestrictNamespaces = true;
        LockPersonality = true;
      };
    };

    networking.firewall.allowedTCPPorts = lib.mkIf cfg.openFirewall (
      [ cfg.port ]
      ++ lib.optional cfg.nfs.enabled cfg.nfs.port
      ++ lib.optional cfg.smb.enabled cfg.smb.port
    );
  };
}
