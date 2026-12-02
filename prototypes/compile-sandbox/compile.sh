set -eu
test "$(id -u)" -ne 0
test ! -w /input

mkdir -p /work/build
cp /input/paper.tex /input/references.bib /work/build/
cd /work/build

latexmk -norc -xelatex -bibtex -no-shell-escape -halt-on-error \
    -interaction=nonstopmode -file-line-error -synctex=1 paper.tex >&2

synctex view -i '9:1:paper.tex' -o paper.pdf > synctex-view.txt
page=$(awk -F: '/^Page:/{print $2; exit}' synctex-view.txt)
x=$(awk -F: '/^x:/{print $2; exit}' synctex-view.txt)
y=$(awk -F: '/^y:/{print $2; exit}' synctex-view.txt)
test -n "$page" && test -n "$x" && test -n "$y"
synctex edit -o "$page:$x:$y:paper.pdf" > synctex-edit.txt

tar -cf - paper.pdf paper.log paper.bbl paper.synctex.gz synctex-view.txt synctex-edit.txt
