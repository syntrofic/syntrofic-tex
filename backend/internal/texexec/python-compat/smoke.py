"""Validate native scientific packages inside the offline runner image."""

from io import BytesIO
from pathlib import Path
from tempfile import TemporaryDirectory

from astropy import units
from Bio.Seq import Seq
from bs4 import BeautifulSoup
import cftime
import cv2
import fitz
import geopandas
import h5py
from lxml import etree
from matplotlib import pyplot
import numpy
import orjson
import pandas
import pyarrow
import pywt
from shapely.geometry import Point
from skimage.filters import sobel
import scipy
import tomli
import xarray
import xgboost
import xlrd
import xxhash
import yaml

assert numpy.__version__ == "2.2.5"
assert scipy.__version__ == "1.14.1"
assert pandas.__version__ == "2.3.3"
assert str(pandas.Series(["text"]).dtype) == "object"
assert (10 * units.cm).to_value(units.mm) == 100
assert str(Seq("ACGT").reverse_complement()) == "ACGT"
assert cv2.cvtColor(numpy.zeros((1, 1, 3), dtype=numpy.uint8), cv2.COLOR_BGR2GRAY).shape == (1, 1)
assert etree.fromstring(b"<root><value>ok</value></root>").findtext("value") == "ok"
assert Point(0, 0).distance(Point(3, 4)) == 5
assert BeautifulSoup("<p>value</p>", "html.parser").p.get_text() == "value"
assert pyarrow.array([1, 2]).to_pylist() == [1, 2]
assert orjson.loads(orjson.dumps({"value": 42})) == {"value": 42}
assert yaml.safe_load("value: 42") == tomli.loads("value = 42")
assert xxhash.xxh32(b"test").hexdigest() == "3e2023cf"
assert xlrd.xldate_as_datetime(45292, 0).strftime("%Y-%m-%d") == "2024-01-01"

pressure = numpy.array([[10.0, 14.0], [18.0, 22.0]])
survey_days = [cftime.Datetime360Day(2001, 2, 30), cftime.Datetime360Day(2001, 3, 1)]
dataset = xarray.Dataset({"pressure": (("time", "station"), pressure)}, coords={"time": survey_days})
with TemporaryDirectory() as temporary:
    output = Path(temporary) / "survey.nc"
    dataset.to_netcdf(output, engine="netcdf4")
    with xarray.open_dataset(output, engine="netcdf4") as saved:
        assert saved.pressure.mean("time").values.tolist() == [14.0, 18.0]
        assert saved.time.values.tolist() == survey_days
    stations = geopandas.GeoDataFrame({"name": ["survey"]}, geometry=[Point(1, 0)], crs="EPSG:4326").to_crs(3857)
    assert round(stations.geometry.x.iloc[0]) == 111319
    output = Path(temporary) / "stations.geojson"
    stations.to_file(output, driver="GeoJSON")
    assert geopandas.read_file(output).to_crs(4326).geometry.iloc[0].equals_exact(Point(1, 0), 1e-10)
with h5py.File(BytesIO(), "w") as hdf:
    hdf.create_dataset("observations", data=pressure)
    assert hdf["observations"][:].sum() == 64.0
low, high = pywt.dwt(pressure[0], "haar")
numpy.testing.assert_allclose(pywt.idwt(low, high, "haar"), pressure[0])
assert sobel(pressure).shape == pressure.shape

matrix = xgboost.DMatrix(numpy.array([[1.0], [2.0]]), label=[1.0, 2.0])
assert xgboost.train({"nthread": 1}, matrix, num_boost_round=1).predict(matrix).shape == (2,)
with fitz.open() as pdf:
    pdf.new_page()
    assert pdf.tobytes().startswith(b"%PDF-")
plot = BytesIO()
pyplot.plot([1, 2], [3, 4])
pyplot.savefig(plot, format="png")
assert plot.getvalue().startswith(b"\x89PNG\r\n\x1a\n")
