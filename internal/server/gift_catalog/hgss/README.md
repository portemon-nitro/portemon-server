# Weekly gift catalog source notes

This directory holds the immutable embedded catalog used by the gift
endpoints: `templates.json` (normalized factual generation fields per
gift variant), `rotation.json` (the editable weekly schedule), and
`manifest.json` (the per-path source accounting).

## Source archive

- Repository: projectpokemon/EventsGallery
- Commit: f1f3095183ee54dca63216164adb1f278714ec55
- Tree converted: `Released/Gen 4/Wondercards/{ENG,JPN,KOR,FRE,GER,ITA,SPA}`
  recursively (590 WC4 files plus 13 directory entries = 603 candidate
  paths, each classified in `manifest.json`).
- Tarball fetch (curl; git-https is not used):

      curl -sL -o events.tar.gz https://codeload.github.com/projectpokemon/EventsGallery/tar.gz/f1f3095183ee54dca63216164adb1f278714ec55
      sha256sum events.tar.gz
      # c2fdc22017e806bf4182461b1f5319dd45d1fd95e5e8ae8619864c267c1d8fe0

- Decoding reference: PKHeX commit
  cd20cbed02fb817663cd52ee711418a5d4563a4c (`PCD.cs`, `PGT.cs`,
  `PK4.cs`, `PokeCrypto`); its archive tarball SHA-256 was
  88c5fca2f4255c9724305b2f10bda2ef27ec64ce69aeea55d353cc4710c8dafa.

## Extraction

The committed offline decoder is `scripts/extract_gift_catalog.py`
(Python 3, standard library only). Run it twice and compare outputs
to verify reproducibility:

    python3 scripts/extract_gift_catalog.py \
        --archive events.tar.gz \
        --archive-sha256 c2fdc22017e806bf4182461b1f5319dd45d1fd95e5e8ae8619864c267c1d8fe0 \
        --out internal/server/gift_catalog/hgss

Distributions with no archived card (currently the Ranger Manaphy
Egg) are first-class curated source input in
`scripts/gift_supplement.json`: the extractor merges them into the
generated catalog deterministically, recomputes their template
digests, and records them under `supplemental_sources` in the
manifest as a separate classification — never as a fabricated
archive path or hash. The 603-path archive accounting is
unchanged by supplements. A rebuild therefore reproduces the
committed `templates.json` and `manifest.json` byte-for-byte,
including the egg, whose ability is 93 (Hydration, Manaphy's
only ability; 67 is Torrent) per the pinned PKHeX PGT ManaphyEgg
conversion and HGSS constants.

Rebuilding preserves an existing `rotation.json` in the output
directory verbatim (after validating its gift IDs against the
generated set): effective schedule revisions are operational
history, not extraction output, and are never rewritten by a
rebuild. Into a directory with no rotation yet, the extractor
writes the default single-revision schedule.

The decoder implements the PGT/PCD semantics directly: WC4 files in
the archive carry the PK4 template already decoded, while an
encrypted (PCD-form) template is decrypted exactly once. The stored
Gen 4 checksum over the template words verifies the result either
way, so a template is never decrypted twice.

## Rights disposition

No LICENSE file exists at the pinned EventsGallery root, so no
redistribution basis for the raw WC4/PCD blobs or card presentation
text was found. Accordingly this catalog commits only normalized
factual generation fields (species/form/level/ball/trainer ids/
gender/nature/ability/PID and IV policies/moves/held item/ribbons/
fateful flag/friendship/egg state, and item/course ids) with full
provenance, per-path SHA-256 digests, and dispositions in
`manifest.json`. No raw archive blobs and no card text are included.

## Editing the schedule

Edit `rotation.json`: revisions are `{effective_week, ordered_gift_ids}`
entries. The first revision is effective week 0 (epoch Monday
2026-01-05T00:00:00Z). To change the future rotation, append a new
revision whose effective week is a future Monday boundary; never
edit or remove a revision that has already taken effect, never drop
a previously served gift id, and never schedule a gift id that has
no template. The server validates the whole catalog at startup and
refuses to serve an invalid one.
