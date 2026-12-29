import { collectDebrids, populateDebrids } from "#ui/lib/config/debrids";
import { collectProfiles, populateProfiles } from "#ui/lib/config/profiles";
import type { Section } from "#ui/lib/config/section";
import { collectUsenet, populateUsenet } from "#ui/lib/config/usenet";
import { collectVirtualFolders, populateVirtualFolders } from "#ui/lib/config/virtual-folders";

const serviceSections: readonly Section[] = [
  { prefix: "debrids", populate: populateDebrids, collect: collectDebrids },
  { prefix: "usenet", populate: populateUsenet, collect: collectUsenet },
  { prefix: "virtual_folders", populate: populateVirtualFolders, collect: collectVirtualFolders },
  { prefix: "profiles", populate: populateProfiles, collect: collectProfiles },
];

export { serviceSections };
