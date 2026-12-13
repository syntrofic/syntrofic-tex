set -eu
compiler=$1
root_file=$2
draft=$3
stop_first=$4
line_errors=$5

mkdir -p /work/project /work/result
if [ -d /input ]; then
  cp -a /input/. /work/project/
fi
if [ -d /converted ]; then
  cp -a /converted/. /work/project/
fi
if [ -d /auxiliary ]; then
  cp -a /auxiliary/. /work/result/
fi
cd /work/project
case "$compiler" in
  pdflatex) set -- -pdf ;;
  latex)    set -- -pdfdvi ;;
  xelatex)  set -- -xelatex ;;
  lualatex) set -- -lualatex ;;
  *) exit 64 ;;
esac

if [ "$stop_first" = true ]; then set -- "$@" -halt-on-error; fi
if [ "$line_errors" = true ]; then set -- "$@" -file-line-error; fi
if [ "$draft" = true ]; then
  { printf '%s' '\PassOptionsToPackage{draft}{graphicx}\PassOptionsToPackage{draft}{graphics}'; cat "./$root_file"; } > /work/draft-root
  cat /work/draft-root > "./$root_file"
fi

# Untrusted project files must not execute arbitrary Perl via latexmkrc, so
# -norc and -no-shell-escape remain strictly enforced inside the sandbox.
status=success
if latexmk -norc -no-shell-escape -interaction=nonstopmode -synctex=1 \
    -outdir=/work/result -jobname=output "$@" "./$root_file" > /work/console.log 2>&1; then
  if [ ! -s /work/result/output.pdf ]; then status=failure; fi
elif [ "$stop_first" = true ]; then
  status=stopped-on-first-error
else
  status=failure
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
