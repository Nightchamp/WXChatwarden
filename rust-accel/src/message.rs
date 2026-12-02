use pyo3::prelude::*;
use roxmltree::{Document, Node, ParsingOptions};

const MAX_CHARS: usize = 2_000_000;
const MAX_ITEMS: usize = 80;
const URL_TAGS: [&str; 6] = [
    "link",
    "url",
    "weburl",
    "streamweburl",
    "dataurl",
    "fullurl",
];
const SKIP_URLS: [&str; 5] = [
    "sourceheadurl",
    "thumburl",
    "thumbfullurl",
    "cdnthumburl",
    "cdnattachurl",
];

type Link = (String, String, String, String);
type Item = (String, String, String, String, String, String);
type Record = (String, usize, Vec<Item>);
type Parts = (i64, Option<Link>, Option<Record>);

fn document(xml: &str) -> Option<Document<'_>> {
    // Also reject declarations inside CDATA, matching the Python input guard.
    let forbidden = xml.as_bytes().split(|b| *b == b'<').skip(1).any(|part| {
        part.get(..8)
            .is_some_and(|p| p.eq_ignore_ascii_case(b"!DOCTYPE"))
            || part
                .get(..7)
                .is_some_and(|p| p.eq_ignore_ascii_case(b"!ENTITY"))
    });
    if forbidden || xml.contains("xmlns") || xml.contains("<!--") || xml.contains("<?") {
        return None;
    }
    Document::parse_with_options(
        xml,
        ParsingOptions {
            allow_dtd: false,
            nodes_limit: 180_000,
        },
    )
    .ok()
}

fn tagged(node: Node<'_, '_>, name: &str) -> bool {
    node.is_element() && node.tag_name().namespace().is_none() && node.tag_name().name() == name
}

fn child<'a, 'input>(node: Node<'a, 'input>, name: &str) -> Option<Node<'a, 'input>> {
    node.children().find(|n| tagged(*n, name))
}

fn text<'a>(node: Node<'a, '_>, name: &str) -> &'a str {
    child(node, name).and_then(|n| n.text()).unwrap_or_default()
}

fn nonempty<'a>(first: &'a str, other: &'a str) -> &'a str {
    if first.is_empty() {
        other
    } else {
        first
    }
}

fn record_url<'a>(item: Node<'a, '_>) -> &'a str {
    let usable = |value: &str| {
        let value = value.trim_start();
        value.starts_with("http://") || value.starts_with("https://")
    };
    for tag in URL_TAGS {
        let value = text(item, tag);
        if usable(value) {
            return value;
        }
    }
    item.descendants()
        .filter(Node::is_element)
        .find_map(|node| {
            let name = node.tag_name().name().to_ascii_lowercase();
            if !name.ends_with("url") || SKIP_URLS.contains(&name.as_str()) {
                return None;
            }
            node.text().filter(|value| usable(value))
        })
        .unwrap_or_default()
}

fn record_parts(root: Node<'_, '_>, fallback_title: &str) -> Option<Record> {
    let mut total = 0;
    let mut selected = Vec::new();
    for item in root
        .descendants()
        .skip(1)
        .filter(|node| tagged(*node, "dataitem"))
    {
        total += 1;
        if selected.len() < MAX_ITEMS {
            selected.push((
                item.attribute("datatype").unwrap_or_default().into(),
                text(item, "sourcename").into(),
                text(item, "sourcetime").into(),
                text(item, "datadesc").into(),
                text(item, "datatitle").into(),
                record_url(item).into(),
            ));
        }
    }
    (total != 0).then(|| {
        (
            nonempty(text(root, "title"), fallback_title).into(),
            total,
            selected,
        )
    })
}

fn parts(raw: &str, subtype: i64) -> Option<Parts> {
    if raw.chars().count() > MAX_CHARS {
        return None;
    }
    let start = raw.find("<msg").or_else(|| raw.find("<appmsg"))?;
    // The Python guard covers the preamble as well as the XML.
    if raw[..start].contains("<!") {
        return None;
    }
    let outer = document(&raw[start..])?;
    let root = outer.root_element();
    let app = root.descendants().find(|node| tagged(*node, "appmsg"))?;
    let raw_kind = text(app, "type").trim();
    // Python also accepts some spellings (for example non-ASCII decimal
    // digits) that Rust does not. Leave such input to the existing parser.
    let kind = if raw_kind.is_empty() {
        subtype
    } else {
        raw_kind.parse().ok()?
    };
    let mut link = None;
    let mut record = None;
    if matches!(kind, 4 | 5) {
        let app_name = root
            .descendants()
            .skip(1)
            .filter(|node| tagged(*node, "appinfo"))
            .find_map(|node| child(node, "appname").map(|value| value.text().unwrap_or_default()))
            .unwrap_or_default();
        link = Some((
            text(app, "title").into(),
            text(app, "des").into(),
            nonempty(text(app, "url"), text(app, "lowurl")).into(),
            nonempty(app_name, text(app, "sourcedisplayname")).into(),
        ));
    } else if kind == 19 {
        if let Some(item) = app
            .descendants()
            .skip(1)
            .find(|node| tagged(*node, "recorditem"))
        {
            let payload = item.text().unwrap_or_default().trim();
            if !payload.is_empty() {
                if payload.chars().count() > MAX_CHARS {
                    return None;
                }
                let inner = document(payload)?;
                record = record_parts(inner.root_element(), text(app, "title"));
            } else if let Some(inner) = item.children().find(Node::is_element) {
                record = record_parts(inner, text(app, "title"));
            }
        }
    }
    Some((kind, link, record))
}

#[pyfunction]
pub fn type49_parts(py: Python<'_>, raw: &str, subtype: i64) -> Option<Parts> {
    py.detach(|| parts(raw, subtype))
}
