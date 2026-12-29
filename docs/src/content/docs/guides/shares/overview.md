---
title: Shares Overview
description: What the WebDAV, NFS, and SMB servers have in common — the library tree, folder naming, and the share cache.
---

A share exposes your library over a network protocol. Decypharr has three: [WebDAV](../webdav/),
[NFS](../nfs/), and [SMB](../smb/).

All three are thin adapters over the same library catalog. They show the same tree, they use the same
folder names, and they stream directly from the debrid or usenet source. Every share is **read-only**.

Shares are independent of the local mount. You can serve NFS while a DFS or rclone mount runs, and you
can enable more than one share at the same time.

## Which share to use

| Share  | Best for                                | Access control            |
|--------|-----------------------------------------|---------------------------|
| WebDAV | Quick access, STRM files, HTTP clients  | Basic Auth                |
| NFS    | Linux and macOS media servers           | Network ranges only       |
| SMB    | Windows clients, mixed networks         | User name, password, and network ranges |

For a local mount on the same host, DFS is faster than any share. Use a share when the client is a
different machine, or when the client cannot use a FUSE mount.

## Library tree

Every share exposes the same top-level tree:

```text
/
├── __all__/          # Every item
├── __bad__/          # Failed or broken items
├── torrents/         # Torrent items
├── nzbs/             # Usenet items
├── realdebrid/       # One folder per configured debrid provider
├── Movies, Shows/    # Your virtual folders
└── version.txt       # Running Decypharr version
```

Each folder holds one directory per item. Nested paths inside an item, such as season directories, are
kept. The same item can appear in more than one folder.

## Virtual folders

Virtual folders are filtered views of the library. Add a `4K` folder, and it shows only the items that
match your filters. The items stay available in `__all__` and in the other folders.

Virtual folders appear in every share and in the local mount. See
[Virtual Folders](../../virtual-folders/) to create them.

## Folder naming

Each library item is a folder named after its release, with its files directly inside. The names are the same in every
share and in the local mount, and they stay the same for the life of the item.

`folder_naming` only matters for libraries of older versions, which could name folders in other ways.
[`decypharr migrate`](../../configuration/#migrating-from-an-older-version) reads it to keep the folder names your media
library already links to. New downloads ignore it.
