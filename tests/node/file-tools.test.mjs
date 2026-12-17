import test from 'node:test';import assert from 'node:assert/strict';import {zipSync,strToU8} from 'fflate';import {extractOffice} from '../../runtime/modules/files/tools.mjs';
test('Office extraction reads actual DOCX/PPTX text and spreadsheet shared-string cell values',()=>{
 const doc=zipSync({'word/document.xml':strToU8('<w:document xmlns:w="urn:w"><w:p><w:r><w:t>ACTUAL &amp; document</w:t></w:r></w:p></w:document>')});assert.match(extractOffice(doc,'.docx').parts[0].text,/ACTUAL & document/);
 const ppt=zipSync({'ppt/slides/slide2.xml':strToU8('<a:p xmlns:a="urn:a"><a:t>SLIDE TWO</a:t></a:p>'),'ppt/slides/slide1.xml':strToU8('<a:p xmlns:a="urn:a"><a:t>SLIDE ONE</a:t></a:p>')});assert.deepEqual(extractOffice(ppt,'.pptx').parts.map(p=>p.text.trim()),['SLIDE ONE','SLIDE TWO']);
 const xls=zipSync({'xl/sharedStrings.xml':strToU8('<sst><si><t>ACTUAL STRING</t></si></sst>'),'xl/worksheets/sheet1.xml':strToU8('<worksheet><row><c t="s"><v>0</v></c><c><v>42</v></c><c t="inlineStr"><is><t>INLINE</t></is></c></row></worksheet>')});assert.match(extractOffice(xls,'.xlsx').parts[0].text,/ACTUAL STRING\t42\tINLINE\t/);
});
test('Office extraction rejects unrelated archives, DTD and expanded content above the bound',()=>{
 assert.throws(()=>extractOffice(zipSync({'a.txt':strToU8('x')}),'.docx'),/no readable/);
 assert.throws(()=>extractOffice(zipSync({'word/document.xml':strToU8('<!DOCTYPE x [<!ENTITY e "value">]><x><t>&e;</t></x>')}),'.docx'),/DTD/);
 assert.throws(()=>extractOffice(zipSync({'word/document.xml':new Uint8Array(9*1048576)}),'.docx'),/Expanded/);
});
