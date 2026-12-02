# Shared release identity for syntrofic-tex.
# Source this file, then call syntrofic_tex_release_identity with the repo root.
# The function sets syntrofic_tex_head, syntrofic_tex_dirty, and syntrofic_tex_revision.

syntrofic_tex_release_identity() {
  local root=$1
  local porcelain
  syntrofic_tex_head=$(git -C "$root" rev-parse HEAD)
  if [[ ! "$syntrofic_tex_head" =~ ^[0-9a-f]{40}$ ]]; then
    printf 'git HEAD is not a full commit id: %s\n' "$syntrofic_tex_head" >&2
    return 1
  fi
  porcelain=$(git -C "$root" status --porcelain)
  syntrofic_tex_dirty=false
  if [[ -n "$porcelain" ]]; then
    syntrofic_tex_dirty=true
  fi
  syntrofic_tex_revision=$syntrofic_tex_head
  if [[ "$syntrofic_tex_dirty" == true ]]; then
    syntrofic_tex_revision=${syntrofic_tex_head}-dirty
  fi
}
