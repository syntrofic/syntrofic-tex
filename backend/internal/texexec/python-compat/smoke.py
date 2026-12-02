"""Validate native scientific packages inside the offline runner image."""

import os
import pickle

os.environ["HOME"] = "/tmp"
os.environ["IPYTHONDIR"] = "/tmp/ipython"
os.environ["XDG_CACHE_HOME"] = "/tmp/cache"

from io import BytesIO, StringIO
from pathlib import Path
from tempfile import TemporaryDirectory
import types
import warnings
import zipfile

import affine
import altair
import apsw
import asciitree
from astropy import units
import atomicwrites
from autograd import grad
from Bio.Seq import Seq
import bitstring
import bleach
import blosc2
from bokeh.models import ColumnDataSource
import bottleneck
from boost_histogram import Histogram
from boost_histogram.axis import Regular as RegularAxis
from bs4 import BeautifulSoup
import cachetools
import cftime
import clarabel
import click
from click.testing import CliRunner
import cligj
import cmyt
from colorspacious import cspace_convert
import CoolProp.CoolProp as CoolPropSI
import cramjam
from cssselect import GenericTranslator
from datetime import date
import cytoolz
import cv2
from decorator import decorator
import deprecation
import diskcache
import donfig
import demes
from docutils.core import publish_parts
import fastparquet
import fitz
import flint
import fsspec
import geopandas
import h5py
import html5lib
import jsonpatch
import jsonpointer
import jsonschema
import h3
import healpy
import highspy
import igraph
import iminuit
from lxml import etree
import ml_dtypes
import more_itertools
import msgpack
import msgspec
import munch
from matplotlib import pyplot
import mpmath
import narwhals
import newick
from nltk.tokenize.regexp import RegexpTokenizer
import numpy
import ply.lex as lex
import optlang
import orjson
import pandas
import peewee
import pyarrow
from google.protobuf.descriptor_pb2 import FileDescriptorProto
from pygments import highlight
import pyclipper
import python_calamine
from pygments.formatters import HtmlFormatter
from pygments.lexers import PythonLexer
import pyrsistent
import pywt
from rich.console import Console
import six
import smart_open
import strictyaml
import texttable
from ruamel.yaml import YAML
import rustworkx
import scipy
import screed
import shapefile
from shapely.geometry import Point
from skimage.filters import sobel
import sortedcontainers
import sqlalchemy
import svgwrite
import tomli
import tomli_w
import toolz
import tqdm
from uncertainties import ufloat
import unyt
import vega_datasets
import vrplib
import webencodings
import xarray
import xyzservices
import xgboost
import xlrd
import xxhash
import yaml
import zfpy
import zstandard
import audioop
import awkward_cpp.cpu_kernels as awkward_kernels
import bcrypt
import brotli
import clingo
import coverage
import crc32c
from cryptography.hazmat.primitives.ciphers.aead import AESGCM
import css_inline
import cvxpy
import fastcan
import google_crc32c
import libcst
import lz4.frame
import mmh3
from multidict import MultiDict
import mypy.nodes
import nh3
import pcodec
import pcodec.standalone as pcodec_standalone
import pi_heif
import pillow_heif
from propcache import cached_property
import pycdfpp
from Crypto.Cipher import AES
from pyinstrument import Profiler
import nacl.secret
import nacl.utils
import pysam
import pyxirr
import rateslib
from river import linear_model
import RobotRaconteur
import simplejson
import soxr
import texture2ddecoder
import tree_sitter_go
import tree_sitter_java
import tree_sitter_python
from tree_sitter import Language, Parser
import ujson
from yarl import URL
import socket
import aiohappyeyeballs
import anyio
from aiosignal import Signal
import annotated_types
from argon2 import PasswordHasher
import ast
import asttokens
import async_timeout
from distlib.version import NormalizedVersion
import distro
import exceptiongroup
import executing
from fastapi import FastAPI
from fastapi.testclient import TestClient
from past.utils import old_div
import h11
import httpcore
import httpx
import idna
from iniconfig import IniConfig
import InSpice
from IPython.core.interactiveshell import InteractiveShell
import jedi
import matplotlib_inline
from matplotlib_inline.backend_inline import new_figure_manager
import openai
import parso
import pkgconfig
import platformdirs
import pluggy
from prompt_toolkit.formatted_text import HTML, to_plain_text
import pure_eval
import py
import pycparser
from pydantic import BaseModel, ValidationError
import pytest
import requests
import retrying
import pkg_resources
import setuptools
import sniffio
import stack_data
from starlette.responses import JSONResponse
import tblib.pickling_support
import termcolor
import traitlets
import typing
from typing_inspection.typing_objects import is_any
import urllib3
import wcwidth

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
assert asciitree.LeftAligned()({"root": {"child": {}}}).splitlines() == ["root", " +-- child"]
assert atomicwrites.__version__ == "1.4.1"
assert peewee.__version__ == "3.17.9"
assert screed.__version__ == "1.1.3"
assert mpmath.power(mpmath.mpf(2), 10) == 1024
assert grad(lambda value: value ** 2)(3.0) == 6.0
assert (ufloat(10, 1) * 2).nominal_value == 20 and (ufloat(10, 1) * 2).std_dev == 2
assert (1 * unyt.m).to(unyt.cm).to_value() == 100
assert bitstring.BitArray("0b1010").uint == 10
assert toolz.get_in(["station", "value"], {"station": {"value": 42}}) == 42
assert list(sortedcontainers.SortedList([3, 1, 2])) == [1, 2, 3]
assert tqdm.tqdm.format_sizeof(1500) == "1.50k"
assert tomli.loads(tomli_w.dumps({"value": 42})) == {"value": 42}
assert "<em>item</em>" in publish_parts("*item*\n", writer_name="html5")["fragment"]
gray = [round(float(channel), 3) for channel in cspace_convert([50, 0, 0], "CIELab", "sRGB1")]
assert gray == [0.466, 0.466, 0.466]
algae = cmyt.algae(0.25)
assert len(algae) == 4 and all(0 <= channel <= 1 for channel in algae)
tree = newick.loads("(A:0.1,B:0.2)root;")[0]
assert tree.name == "root" and [node.name for node in tree.descendants] == ["A", "B"]
assert tree.descendants[1].length == 0.2
graph = demes.loads("time_units: generations\ndemes:\n- name: A\n  epochs:\n  - start_size: 100\n")
assert graph["A"].epochs[0].start_size == 100
frame = narwhals.from_native(pandas.DataFrame({"value": [1, 2]}), eager_only=True)
assert frame.get_column("value").to_list() == [1, 2]
chart = altair.Chart(pandas.DataFrame({"x": [1], "y": [2]})).mark_bar().encode(x="x:Q", y="y:Q")
assert chart.to_dict()["mark"]["type"] == "bar"
schema = {"type": "object", "properties": {"value": {"type": "integer"}}, "required": ["value"]}
jsonschema.validate({"value": 42}, schema)
rejected = False
try:
    jsonschema.validate({"value": "42"}, schema)
except jsonschema.ValidationError:
    rejected = True
assert rejected
memory = fsspec.filesystem("memory")
memory.pipe("survey.txt", b"ok")
assert memory.cat("survey.txt") == b"ok"
round_trip = YAML()
document = StringIO()
round_trip.dump({"value": 42}, document)
assert round_trip.load(document.getvalue())["value"] == 42
drawing = svgwrite.Drawing(size=("10px", "10px"))
drawing.add(drawing.circle(center=(5, 5), r=2))
assert "<svg" in drawing.tostring() and "circle" in drawing.tostring()
x_var = optlang.Variable("x", lb=0)
y_var = optlang.Variable("y", lb=0)
linear = optlang.Model(name="tiny")
linear.objective = optlang.Objective(x_var + 2 * y_var, direction="max")
linear.add(optlang.Constraint(x_var + y_var, ub=1))
linear.optimize()
assert linear.status == "optimal" and linear.objective.value == 2

assert affine.Affine.translation(3, 4) * (1, 2) == (4, 6)
assert bleach.clean("a < b") == "a &lt; b"
source = ColumnDataSource({"value": [1, 2]})
assert list(source.data["value"]) == [1, 2]
cache = cachetools.LRUCache(maxsize=2)
cache["value"] = 42
assert cache["value"] == 42


@click.command()
def greet():
    click.echo("survey")


assert CliRunner().invoke(greet).output == "survey\n"
feature = next(cligj.normalize_feature_inputs(None, None, ["3, 4"]))
assert feature["geometry"]["type"] == "Point"
assert feature["geometry"]["coordinates"] == [3.0, 4.0]
note_xpath = GenericTranslator().css_to_xpath("p.note")
note_root = etree.fromstring(b'<div><p class="note">ok</p><p>no</p></div>')
assert note_root.xpath(note_xpath)[0].text == "ok"


@decorator
def prefix(function, *args, **kwargs):
    return "ok-" + function(*args, **kwargs)


@prefix
def item():
    return "survey"


assert item() == "ok-survey"


@deprecation.deprecated(deprecated_in="1.0", removed_in="2.0", current_version="1.5", details="use the new helper")
def legacy_value():
    return 7


with warnings.catch_warnings(record=True) as caught:
    warnings.simplefilter("always")
    assert legacy_value() == 7
assert any(issubclass(warning.category, DeprecationWarning) for warning in caught)
survey_config = donfig.Config("survey", defaults=[{"value": 42}], paths=[])
assert survey_config.get("value") == 42
page = html5lib.parse("<p>ok</p>")
assert page.find(".//{http://www.w3.org/1999/xhtml}p").text == "ok"
assert jsonpatch.apply_patch({"value": 1}, [{"op": "replace", "path": "/value", "value": 2}]) == {"value": 2}
assert jsonpointer.resolve_pointer({"station": {"value": 42}}, "/station/value") == 42
assert more_itertools.ilen(iter([1, 2, 3])) == 3
assert munch.munchify({"value": 42}).value == 42
assert RegexpTokenizer(r"\w+").tokenize("one two") == ["one", "two"]
scanner = types.ModuleType("survey_lex")
scanner.tokens = ("WORD",)
scanner.t_WORD = r"[A-Za-z]+"
scanner.__file__ = "survey_lex.py"
lexer = lex.lex(module=scanner, optimize=False, errorlog=lex.NullLogger())
lexer.input("Hi")
token = lexer.token()
assert token.type == "WORD" and token.value == "Hi"
colored = highlight("value = 42\n", PythonLexer(), HtmlFormatter(nowrap=True))
assert "value" in colored and "42" in colored
assert pyrsistent.pmap({"value": 1}).set("value", 2)["value"] == 2
console_buffer = StringIO()
Console(file=console_buffer, force_terminal=False, color_system=None, width=20).print("survey")
assert "survey" in console_buffer.getvalue()
assert six.ensure_str(b"ok") == "ok"
assert strictyaml.load("value: 42", strictyaml.Map({"value": strictyaml.Int()})).data == {"value": 42}
grid = texttable.Texttable()
grid.set_deco(0)
grid.add_rows([["name"], ["survey"]])
assert "survey" in grid.draw()
iris = vega_datasets.local_data.iris()
assert len(iris) == 150
assert sorted(iris["species"].unique()) == ["setosa", "versicolor", "virginica"]
assert webencodings.lookup("utf-8").name == "utf-8"
assert xyzservices.providers.OpenStreetMap.Mapnik.url == "https://tile.openstreetmap.org/{z}/{x}/{y}.png"

pressure = numpy.array([[10.0, 14.0], [18.0, 22.0]])
survey_days = [cftime.Datetime360Day(2001, 2, 30), cftime.Datetime360Day(2001, 3, 1)]
dataset = xarray.Dataset({"pressure": (("time", "station"), pressure)}, coords={"time": survey_days})
database = peewee.SqliteDatabase(":memory:")


class Marker(peewee.Model):
    label = peewee.TextField()

    class Meta:
        database = database


database.create_tables([Marker])
Marker.create(label="ok")
assert Marker.get().label == "ok"

with TemporaryDirectory() as temporary:
    note = Path(temporary) / "note.txt"
    with atomicwrites.atomic_write(note) as handle:
        handle.write("ok")
    assert note.read_text() == "ok"
    with diskcache.Cache(temporary) as cache:
        cache.set("value", 42)
        assert cache.get("value") == 42
    copied = Path(temporary) / "smart.txt"
    with smart_open.open(copied, "w") as handle:
        handle.write("ok")
    with smart_open.open(copied) as handle:
        assert handle.read() == "ok"
    fasta = Path(temporary) / "sample.fa"
    fasta.write_text(">sample\nACGT\n")
    records = screed.read_fasta_sequences(str(fasta))
    assert list(records) == ["sample"] and records["sample"].sequence == "ACGT"
    instance = Path(temporary) / "tiny.vrp"
    instance.write_text(
        "NAME : tiny\nTYPE : CVRP\nDIMENSION : 2\nEDGE_WEIGHT_TYPE : EUC_2D\n"
        "CAPACITY : 10\nNODE_COORD_SECTION\n1 0 0\n2 3 4\nDEMAND_SECTION\n1 0\n2 1\n"
        "DEPOT_SECTION\n1\nEOF\n"
    )
    assert vrplib.read_instance(instance)["edge_weight"][0][1] == 5
    shapefile_path = Path(temporary) / "survey.shp"
    with shapefile.Writer(str(shapefile_path), shapeType=shapefile.POINT) as writer:
        writer.field("name", "C")
        writer.point(1, 2)
        writer.record("survey")
    with shapefile.Reader(str(shapefile_path)) as reader:
        assert [list(point) for point in reader.shape(0).points] == [[1.0, 2.0]]
        assert reader.record(0)[0] == "survey"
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
assert apsw.Connection(":memory:").execute("select 42").fetchone()[0] == 42
packed = blosc2.pack_array(numpy.arange(4))
numpy.testing.assert_array_equal(blosc2.unpack_array(packed), numpy.arange(4))
assert bottleneck.nanmean(numpy.array([1.0, numpy.nan, 3.0])) == 2.0
histogram = Histogram(RegularAxis(2, 0, 2))
histogram.fill([0.2, 1.2])
assert histogram.sum() == 2 and histogram[0] == 1
settings = clarabel.DefaultSettings()
settings.verbose = False
quadratic = scipy.sparse.csc_matrix([[2.0]])
clarabel_solver = clarabel.DefaultSolver(
    quadratic,
    numpy.array([-2.0]),
    scipy.sparse.csc_matrix([[1.0]]),
    numpy.array([1.0]),
    [clarabel.NonnegativeConeT(1)],
    settings,
)
clarabel_solution = clarabel_solver.solve()
assert clarabel_solution.status == clarabel.SolverStatus.Solved
assert abs(clarabel_solution.x[0] - 1.0) < 1e-3
boiling = CoolPropSI.PropsSI("T", "P", 101325, "Q", 0, "Water")
assert abs(boiling - 373.124) < 0.2
assert bytes(cramjam.gzip.decompress(cramjam.gzip.compress(b"survey"))) == b"survey"
assert cytoolz.get_in(["station", "value"], {"station": {"value": 42}}) == 42
assert int(flint.fmpz(2) ** 10) == 1024
cell = h3.latlng_to_cell(0, 0, 1)
assert h3.is_valid_cell(cell) and h3.get_resolution(cell) == 1
assert healpy.nside2npix(2) == 48
highs = highspy.Highs()
highs.silent()
decision = highs.addVariable(lb=0, obj=1)
highs.addConstr(decision >= 1)
highs.solve()
assert abs(highs.val(decision) - 1) < 1e-6
ring = igraph.Graph.Ring(3)
assert ring.vcount() == 3 and ring.ecount() == 3


def squared_shift(value):
    return (value - 3) ** 2


fit = iminuit.Minuit(squared_shift, value=0.0)
fit.migrad()
assert abs(fit.values["value"] - 3) < 1e-3
assert numpy.array([1, 2], dtype=ml_dtypes.bfloat16).dtype.name == "bfloat16"
assert msgpack.unpackb(msgpack.packb({"value": 42})) == {"value": 42}
assert msgspec.json.decode(msgspec.json.encode({"value": 42})) == {"value": 42}
assert FileDescriptorProto(name="survey.proto").name == "survey.proto"
assert pyclipper.Area(((0, 0), (10, 0), (10, 10), (0, 10))) == 100
graph = rustworkx.PyGraph()
left = graph.add_node("left")
right = graph.add_node("right")
graph.add_edge(left, right, 5)
assert graph.num_nodes() == 2 and graph.num_edges() == 1
engine = sqlalchemy.create_engine("sqlite:///:memory:")
with engine.connect() as connection:
    assert connection.execute(sqlalchemy.text("select 42")).scalar_one() == 42
compressed = zstandard.ZstdCompressor().compress(b"survey")
assert zstandard.ZstdDecompressor().decompress(compressed) == b"survey"
encoded = zfpy.compress_numpy(numpy.arange(8, dtype=numpy.float64), tolerance=1e-6)
numpy.testing.assert_allclose(zfpy.decompress_numpy(encoded), numpy.arange(8), atol=1e-4)
workbook = BytesIO()
with zipfile.ZipFile(workbook, "w") as archive:
    archive.writestr(
        "[Content_Types].xml",
        "<?xml version=\"1.0\" encoding=\"UTF-8\" standalone=\"yes\"?>"
        "<Types xmlns=\"http://schemas.openxmlformats.org/package/2006/content-types\">"
        "<Default Extension=\"rels\" ContentType=\"application/vnd.openxmlformats-package.relationships+xml\"/>"
        "<Default Extension=\"xml\" ContentType=\"application/xml\"/>"
        "<Override PartName=\"/xl/workbook.xml\" ContentType=\"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml\"/>"
        "<Override PartName=\"/xl/worksheets/sheet1.xml\" ContentType=\"application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml\"/>"
        "</Types>",
    )
    archive.writestr(
        "_rels/.rels",
        "<?xml version=\"1.0\" encoding=\"UTF-8\" standalone=\"yes\"?>"
        "<Relationships xmlns=\"http://schemas.openxmlformats.org/package/2006/relationships\">"
        "<Relationship Id=\"rId1\" Type=\"http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument\" Target=\"xl/workbook.xml\"/>"
        "</Relationships>",
    )
    archive.writestr(
        "xl/workbook.xml",
        "<?xml version=\"1.0\" encoding=\"UTF-8\" standalone=\"yes\"?>"
        "<workbook xmlns=\"http://schemas.openxmlformats.org/spreadsheetml/2006/main\" xmlns:r=\"http://schemas.openxmlformats.org/officeDocument/2006/relationships\">"
        "<sheets><sheet name=\"survey\" sheetId=\"1\" r:id=\"rId1\"/></sheets></workbook>",
    )
    archive.writestr(
        "xl/_rels/workbook.xml.rels",
        "<?xml version=\"1.0\" encoding=\"UTF-8\" standalone=\"yes\"?>"
        "<Relationships xmlns=\"http://schemas.openxmlformats.org/package/2006/relationships\">"
        "<Relationship Id=\"rId1\" Type=\"http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet\" Target=\"worksheets/sheet1.xml\"/>"
        "</Relationships>",
    )
    archive.writestr(
        "xl/worksheets/sheet1.xml",
        "<?xml version=\"1.0\" encoding=\"UTF-8\" standalone=\"yes\"?>"
        "<worksheet xmlns=\"http://schemas.openxmlformats.org/spreadsheetml/2006/main\">"
        "<sheetData><row r=\"1\"><c r=\"A1\" t=\"inlineStr\"><is><t>survey</t></is></c></row></sheetData>"
        "</worksheet>",
    )
with TemporaryDirectory() as temporary:
    sheet = Path(temporary) / "survey.xlsx"
    sheet.write_bytes(workbook.getvalue())
    with python_calamine.CalamineWorkbook.from_path(sheet) as loaded:
        assert loaded.get_sheet_by_name("survey").to_python() == [["survey"]]
    table = pandas.DataFrame({"value": [1, 2]})
    parquet = Path(temporary) / "survey.parquet"
    fastparquet.write(parquet, table)
    assert fastparquet.ParquetFile(parquet).to_pandas()["value"].tolist() == [1, 2]
with fitz.open() as pdf:
    pdf.new_page()
    assert pdf.tobytes().startswith(b"%PDF-")
plot = BytesIO()
pyplot.plot([1, 2], [3, 4])
pyplot.savefig(plot, format="png")
assert plot.getvalue().startswith(b"\x89PNG\r\n\x1a\n")

infos = aiohappyeyeballs.addr_to_addr_infos(("example.test", 443))
assert infos[0][0] == socket.AF_INET and infos[0][4] == ("example.test", 443)


async def recorded_signal():
    signal = Signal(None)
    seen = []

    async def record(value):
        seen.append(value)

    signal.append(record)
    signal.freeze()
    await signal.send(42)
    async with async_timeout.timeout(5):
        library = sniffio.current_async_library()
    return seen, library


assert anyio.run(recorded_signal) == ([42], "asyncio")
assert annotated_types.Gt(0).gt == 0
hasher = PasswordHasher(time_cost=1, memory_cost=8, parallelism=1)
digest = hasher.hash("survey")
assert hasher.verify(digest, "survey")
tokens = asttokens.ASTTokens("value = 42", parse=True)
assert tokens.get_text(tokens.tree.body[0].targets[0]) == "value"
assert NormalizedVersion("1.2") == NormalizedVersion("1.2.0")
assert distro.id() == "debian"
try:
    raise exceptiongroup.ExceptionGroup("survey", [ValueError("x")])
except exceptiongroup.ExceptionGroup as group:
    assert isinstance(group.exceptions[0], ValueError)
source = executing.Source("survey.py", ["value = 42\n"])
assert source.tree.body[0].targets[0].id == "value"
assert old_div(7, 2) == 3
request = h11.Request(method="GET", target="/survey", headers=[("Host", "example.test")])
assert request.method == b"GET" and request.target == b"/survey"
url = httpcore.URL("https://example.test/survey")
assert url.host == b"example.test" and url.target == b"/survey"
http_request = httpx.Request("GET", "https://example.test/survey", params={"q": "1"})
assert str(http_request.url) == "https://example.test/survey?q=1"
assert idna.encode("bücher").decode("ascii") == "xn--bcher-kva"
prepared = requests.Request("GET", "https://example.test/survey", params={"q": "1"}).prepare()
assert prepared.url == "https://example.test/survey?q=1"
parsed = urllib3.util.parse_url("https://user:secret@example.test:8443/survey?q=1")
assert parsed.host == "example.test" and parsed.port == 8443 and parsed.path == "/survey"
expression = ast.parse("2 + value", mode="eval").body
assert pure_eval.Evaluator({"value": 40})[expression] == 42
assert py.xml.escape("<survey>") == "&lt;survey&gt;"
parsed_c = pycparser.c_parser.CParser().parse("int survey(void) { return 42; }")
assert parsed_c.ext[0].decl.name == "survey"
module = parso.parse("value = 42")
assert module.get_first_leaf().value == "value"
completions = [item.name for item in jedi.Script("value = 42\nvalu").complete(2, 4)]
assert "value" in completions
assert matplotlib_inline.version_info == (0, 2, 1)
figure_manager = new_figure_manager(1, figsize=(1, 1))
assert figure_manager.canvas.figure.get_size_inches().tolist() == [1.0, 1.0]
client = openai.OpenAI(api_key="test", base_url="https://example.test/v1")
assert client.base_url.host == "example.test" and client.base_url.path == "/v1/"
assert platformdirs.user_cache_dir("survey").endswith("survey")
assert to_plain_text(HTML("<b>survey</b>")) == "survey"
assert is_any(typing.Any)
assert pkg_resources.parse_version("1.2.0") > pkg_resources.parse_version("1.1.9")
assert setuptools.__version__ == "76.0.0"
colored = termcolor.colored("survey", "green", force_color=True)
assert "survey" in colored and colored != "survey"
assert wcwidth.wcswidth("survey") == 6
parsed_url_body = JSONResponse({"value": 42}).body
assert b"42" in parsed_url_body


class SurveyModel(BaseModel):
    value: int


assert SurveyModel(value=42).value == 42
rejected_model = False
try:
    SurveyModel(value="no")
except ValidationError:
    rejected_model = True
assert rejected_model


class SurveyTraits(traitlets.HasTraits):
    value = traitlets.Int()


assert SurveyTraits(value=42).value == 42
hook = pluggy.HookspecMarker("survey")
impl = pluggy.HookimplMarker("survey")


class SurveySpec:
    @hook
    def value(self):
        pass


class SurveyPlugin:
    @impl
    def value(self):
        return 42


manager = pluggy.PluginManager("survey")
manager.add_hookspecs(SurveySpec)
manager.register(SurveyPlugin())
assert manager.hook.value() == [42]
attempts = {"count": 0}


@retrying.retry(stop_max_attempt_number=3, wait_fixed=0)
def flaky_survey():
    attempts["count"] += 1
    if attempts["count"] < 2:
        raise RuntimeError("again")
    return 42


assert flaky_survey() == 42 and attempts["count"] == 2
api = FastAPI()


@api.get("/survey")
def survey_value():
    return {"value": 42}


assert TestClient(api).get("/survey").json() == {"value": 42}
shell = InteractiveShell.instance()
cell = shell.run_cell("survey = 40 + 2", store_history=False, silent=True)
assert cell.success and shell.user_ns["survey"] == 42
circuit = InSpice.Circuit("survey")
circuit.R("1", "out", circuit.gnd, 1000)
netlist = str(circuit)
assert "R1" in netlist and "1000" in netlist
try:
    found_pkgconfig = pkgconfig.exists("this-package-is-absent")
except OSError as error:
    assert "pkg-config" in str(error)
else:
    assert found_pkgconfig is False
tblib.pickling_support.install()
try:
    raise ValueError("survey")
except ValueError as exc:
    restored = pickle.loads(pickle.dumps(exc))
assert str(restored) == "survey"

with TemporaryDirectory() as temporary:
    config_path = Path(temporary) / "survey.ini"
    config_path.write_text("[survey]\nvalue = 42\n")
    assert IniConfig(str(config_path))["survey"]["value"] == "42"
    frame_path = Path(temporary) / "survey_frame.py"
    frame_source = "def survey():\n    import inspect\n    return inspect.currentframe()\n"
    frame_path.write_text(frame_source)
    namespace = {}
    exec(compile(frame_source, str(frame_path), "exec"), namespace)
    frame_info = stack_data.FrameInfo(namespace["survey"]())
    assert frame_info.code.co_name == "survey"
    test_path = Path(temporary) / "test_survey.py"
    test_path.write_text(
        "import pytest\n\n"
        "def test_value():\n"
        "    assert 1 + 1 == 2\n\n"
        "@pytest.mark.asyncio\n"
        "async def test_async_value():\n"
        "    assert True\n\n"
        "def test_bench(benchmark):\n"
        "    assert benchmark(lambda: 42) == 42\n"
    )
    pytest_code = pytest.main([
        "-q",
        "--noconftest",
        "-p",
        "no:cacheprovider",
        "--benchmark-min-rounds=1",
        "--benchmark-warmup=off",
        str(test_path),
    ])
assert pytest_code == 0
assert audioop.mul(b"\x00\x01", 2, 2) == b"\x00\x02"
assert str(awkward_kernels.libpath).endswith(".so")
assert bcrypt.checkpw(b"survey", bcrypt.hashpw(b"survey", bcrypt.gensalt(rounds=4)))
assert brotli.decompress(brotli.compress(b"survey")) == b"survey"
control = clingo.Control()
control.add("base", [], "value(42).")
control.ground([("base", [])])
shown = []
control.solve(on_model=lambda model: shown.extend(str(symbol) for symbol in model.symbols(shown=True)))
assert shown == ["value(42)"]
measured = coverage.Coverage(data_file=None, auto_data=False)
measured.start()
covered = 40 + 2
measured.stop()
assert covered == 42
assert crc32c.crc32c(b"") == 0
assert google_crc32c.value(b"") == 0
aesgcm = AESGCM(b"0" * 16)
nonce = b"1" * 12
sealed = aesgcm.encrypt(nonce, b"survey", None)
assert aesgcm.decrypt(nonce, sealed, None) == b"survey"
inlined = css_inline.inline("<p>survey</p>", extra_css="p { color: red }")
assert "survey" in inlined and "color:red" in inlined.replace(" ", "")
decision_value = cvxpy.Variable()
solved = cvxpy.Problem(cvxpy.Minimize(decision_value), [decision_value >= 1]).solve(solver=cvxpy.SCIPY)
assert abs(solved - 1) < 1e-6
selected = fastcan.FastCan(n_features_to_select=1, verbose=0).fit(
    numpy.array([[0.0], [1.0], [2.0]]),
    numpy.array([1.0, 3.0, 5.0]),
)
assert selected.support_[0]
statement = libcst.parse_module("value = 42\n").body[0].body[0]
assert statement.targets[0].target.value == "value"
assert lz4.frame.decompress(lz4.frame.compress(b"survey")) == b"survey"
assert mmh3.hash(b"survey") != mmh3.hash(b"other")
assert MultiDict([("value", 42), ("value", 7)]).getall("value") == [42, 7]
assert mypy.nodes.Var("value").name == "value"
assert nh3.clean("<b>survey</b>") == "<b>survey</b>"
assert "script" not in nh3.clean("<script>survey</script>")
integers = numpy.array([1, 2, 3, 4], dtype=numpy.int32)
numpy.testing.assert_array_equal(
    pcodec_standalone.simple_decompress(pcodec_standalone.simple_compress(integers, pcodec.ChunkConfig())),
    integers,
)
pi_heif.register_heif_opener()
pillow_heif.register_heif_opener()
assert pillow_heif.libheif_version() == "1.20.2"


class SurveyCache:
    def __init__(self):
        self.calls = 0

    @cached_property
    def value(self):
        self.calls += 1
        return 42


survey_cache = SurveyCache()
assert survey_cache.value == 42 and survey_cache.value == 42 and survey_cache.calls == 1
loaded_cdf = pycdfpp.load(bytes(pycdfpp.save(pycdfpp.CDF())))
assert list(loaded_cdf.keys()) == []
aes_key = b"0" * 16
aes_cipher = AES.new(aes_key, AES.MODE_GCM)
aes_blob, aes_tag = aes_cipher.encrypt_and_digest(b"survey")
assert AES.new(aes_key, AES.MODE_GCM, nonce=aes_cipher.nonce).decrypt_and_verify(aes_blob, aes_tag) == b"survey"
profiler = Profiler()
profiler.start()
profiled = sum(range(1000))
profiler.stop()
assert profiled == 499500 and profiler.output_text(unicode=False, color=False)
secret_key = nacl.utils.random(nacl.secret.SecretBox.KEY_SIZE)
secret_box = nacl.secret.SecretBox(secret_key)
assert secret_box.decrypt(secret_box.encrypt(b"survey")) == b"survey"
alignment_header = pysam.AlignmentHeader.from_dict({"HD": {"VN": "1.0"}, "SQ": [{"SN": "survey", "LN": 8}]})
assert alignment_header.references == ("survey",)
assert abs(pyxirr.xirr([date(2020, 1, 1), date(2021, 1, 1)], [-100, 110]) - 0.1) < 1e-3
assert float(rateslib.Dual(2, ["value"], [1.0])) == 2
regression = linear_model.LinearRegression()
regression.learn_one({"value": 0.0}, 0.0)
regression.learn_one({"value": 1.0}, 1.0)
assert regression.predict_one({"value": 1.0}) > regression.predict_one({"value": 0.0})
raconteur = RobotRaconteur.RobotRaconteurNode()
assert isinstance(raconteur.NodeName, str)
raconteur.Shutdown()
assert simplejson.loads(simplejson.dumps({"value": 42})) == {"value": 42}
resampled = soxr.resample(numpy.array([0.0, 1.0, 0.0, -1.0], dtype=numpy.float32), 4, 2)
assert resampled.shape == (2,)
assert len(texture2ddecoder.decode_bc1(b"\x00" * 8, 4, 4)) == 64
python_parser = Parser(Language(tree_sitter_python.language()))
assert python_parser.parse(b"value = 42").root_node.type == "module"
go_parser = Parser(Language(tree_sitter_go.language()))
assert go_parser.parse(b"package survey\n").root_node.type == "source_file"
java_parser = Parser(Language(tree_sitter_java.language()))
assert java_parser.parse(b"class Survey {}").root_node.child_count >= 1
assert ujson.loads(ujson.dumps({"value": 42})) == {"value": 42}
parsed_yarl = URL("https://example.test/survey")
assert parsed_yarl.host == "example.test" and parsed_yarl.path == "/survey"
