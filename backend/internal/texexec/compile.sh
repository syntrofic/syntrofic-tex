set -eu
compiler=$1
root_file=$2
draft=$3
stop_first=$4
line_errors=$5
fast_eligible=${6:-false}
preamble_hash=${7:-}
use_fmt=${8:-false}

cleanup_draft() {
  if [ -f /work/.orig-root ]; then
    mv -f /work/.orig-root "./$root_file" 2>/dev/null || true
  fi
}
trap cleanup_draft EXIT

cd /work/project
case "$compiler" in
  pdflatex) latexmk_flag=-pdf ;;
  latex)    latexmk_flag=-pdfdvi ;;
  xelatex)  latexmk_flag=-xelatex ;;
  lualatex) latexmk_flag=-lualatex ;;
  *) exit 64 ;;
esac

if [ "$draft" = true ]; then
  cp -p "./$root_file" /work/.orig-root
  { printf '%s' '\PassOptionsToPackage{draft}{graphicx}\PassOptionsToPackage{draft}{graphics}'; cat /work/.orig-root; } > "./$root_file"
fi

ctrl_hash() {
  (
    cd /work/result
    cksum output.aux output.toc output.lof output.lot output.out output.bcf output.idx output.glo 2>/dev/null || true
  )
}

status=success
fast_done=false

# Fast-path: when auxiliaries and prior outputs are already warm in /work/result
# and only .tex files changed, attempt a single direct engine pass before falling
# back to latexmk if cross-references, citations, or compilation status require it.
if [ "$fast_eligible" = true ] && [ -f /work/result/output.aux ]; then
  set -- -no-shell-escape -interaction=nonstopmode -synctex=1 -recorder -output-directory=/work/result -jobname=output
  if [ "$stop_first" = true ]; then set -- "$@" -halt-on-error; fi
  if [ "$line_errors" = true ]; then set -- "$@" -file-line-error; fi

  fmt_used=false
  if [ "$compiler" = pdflatex ] && [ "$draft" != true ] && [ "$use_fmt" = true ] && [ -n "$preamble_hash" ]; then
    if [ ! -f /work/result/preamble.fmt ] || [ ! -f /work/result/.preamble.hash ] || [ "$(cat /work/result/.preamble.hash 2>/dev/null || true)" != "$preamble_hash" ]; then
      rm -f /work/result/preamble.fmt /work/result/.preamble.hash
      if pdflatex -no-shell-escape -ini -interaction=nonstopmode -jobname=/work/result/preamble "&pdflatex" mylatexformat.ltx "\"\"\"$root_file\"\"\"" >/dev/null 2>&1 && [ -s /work/result/preamble.fmt ]; then
        printf '%s' "$preamble_hash" > /work/result/.preamble.hash
      else
        rm -f /work/result/preamble.fmt /work/result/.preamble.hash
      fi
    fi
    if [ -s /work/result/preamble.fmt ]; then
      fmt_used=true
    fi
  fi

  before_ctrl=$(ctrl_hash)
  fast_rc=0
  if [ "$fmt_used" = true ]; then
    "$compiler" "$@" -fmt=/work/result/preamble "./$root_file" > /work/console.log 2>&1 || fast_rc=$?
    if [ "$fast_rc" -ne 0 ]; then
      rm -f /work/result/preamble.fmt /work/result/.preamble.hash
    fi
  else
    "$compiler" "$@" "./$root_file" > /work/console.log 2>&1 || fast_rc=$?
  fi

  if [ "$fast_rc" -eq 0 ] && [ -s /work/result/output.pdf ] && [ -f /work/result/output.log ]; then
    after_ctrl=$(ctrl_hash)
    if [ "$before_ctrl" = "$after_ctrl" ] && ! grep -Eq 'Rerun to |Label\(s\) may have changed|There were undefined (references|citations)|Please \(re\)run (Biber|BibTeX)|Package rerunfilecheck Warning|No file output\.' /work/result/output.log; then
      fast_done=true
    fi
  fi
fi

if [ "$fast_done" != true ]; then
  set -- "$latexmk_flag"
  if [ "$stop_first" = true ]; then set -- "$@" -halt-on-error; fi
  if [ "$line_errors" = true ]; then set -- "$@" -file-line-error; fi

  # Untrusted project files must not execute arbitrary Perl via latexmkrc, so
  # -norc and -no-shell-escape remain strictly enforced inside the sandbox.
  if latexmk -norc -no-shell-escape -interaction=nonstopmode -synctex=1 \
      -outdir=/work/result -jobname=output "$@" "./$root_file" > /work/console.log 2>&1; then
    if [ ! -s /work/result/output.pdf ]; then status=failure; fi
  elif [ "$stop_first" = true ]; then
    status=stopped-on-first-error
  else
    status=failure
  fi
fi

cd /work/result
if [ ! -f output.log ]; then cp /work/console.log output.log; fi
printf '%s\n' "$status" > status
set -- status
for output in output.pdf output.log output.synctex.gz output.blg output.bbl output.aux output.xdv output.fdb_latexmk \
    output.idx output.ind output.ilg output.gls output.glo output.glg output.bcf output.run.xml output.acn output.acr output.alg output.fls \
    output.toc output.lof output.lot output.out; do
  if [ -f "$output" ] && [ ! -L "$output" ]; then set -- "$@" "$output"; fi
done
if [ "$status" = success ]; then
  remaining=4194304
  for output in output.nav output.snm; do
    if [ -f "$output" ] && [ ! -L "$output" ]; then
      size=$(wc -c < "$output")
      if [ "$size" -le "$remaining" ]; then
        remaining=$((remaining - size))
        set -- "$@" "$output"
      fi
    fi
  done
fi
tar -cf - "$@"
