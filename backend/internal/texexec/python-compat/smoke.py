"""Validate native scientific packages inside the offline runner image."""

from io import BytesIO

from astropy import units
from Bio.Seq import Seq
import cv2
import fitz
from lxml import etree
from matplotlib import pyplot
import numpy
import pandas
from shapely.geometry import Point
import scipy
import xgboost

assert numpy.__version__ == "2.2.5"
assert scipy.__version__ == "1.14.1"
assert pandas.__version__ == "2.3.3"
assert str(pandas.Series(["text"]).dtype) == "object"
assert (10 * units.cm).to_value(units.mm) == 100
assert str(Seq("ACGT").reverse_complement()) == "ACGT"
assert cv2.cvtColor(numpy.zeros((1, 1, 3), dtype=numpy.uint8), cv2.COLOR_BGR2GRAY).shape == (1, 1)
assert etree.fromstring(b"<root><value>ok</value></root>").findtext("value") == "ok"
assert Point(0, 0).distance(Point(3, 4)) == 5
matrix = xgboost.DMatrix(numpy.array([[1.0], [2.0]]), label=[1.0, 2.0])
assert xgboost.train({"nthread": 1}, matrix, num_boost_round=1).predict(matrix).shape == (2,)
with fitz.open() as pdf:
    pdf.new_page()
    assert pdf.tobytes().startswith(b"%PDF-")
plot = BytesIO()
pyplot.plot([1, 2], [3, 4])
pyplot.savefig(plot, format="png")
assert plot.getvalue().startswith(b"\x89PNG\r\n\x1a\n")
