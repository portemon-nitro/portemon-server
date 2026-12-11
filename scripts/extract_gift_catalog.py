#!/usr/bin/env python3
"""Offline decoder for the pinned Gen 4 wondercard archive.

Reads the pinned EventsGallery tarball (Wondercards tree) and emits the
normalized factual catalog under internal/server/gift_catalog/hgss/.
Implements the pinned PKHeX PCD/PGT semantics: a WC4 file carries the
PGT template with its PK4 template already decoded, while a PCD file
carries the same template encrypted (PGT.VerifyGiftEncryption). The
decoder detects encryption from the Gen 4 stored-data terminator word
(PokeCrypto.IsEncrypted45) and, when present, applies Decrypt45 exactly
once; the stored checksum over words 8..136 then verifies the result.
Raw archive bytes and card presentation text are never written out:
only factual generation fields, provenance, and per-path SHA-256
digests reach the catalog and manifest.
"""

import argparse
import hashlib
import json
import re
import struct
import sys
import tarfile
from pathlib import Path

# Gen 4 text tables (value -> character), transcribed from the pinned
# StringConverter4Util tables. Index 0 is the terminator slot.
TABLE_INT = "\uffff\u3000ぁあぃいぅうぇえぉおかがきぎくぐけげこごさざしじすずせぜそぞただちぢっつづてでとどなにぬねのはばぱひびぴふぶぷへべぺほぼぽまみむめもゃやゅゆょよらりるれろわをんァアィイゥウェエォオカガキギクグケゲコゴサザシジスズセゼソゾタダチヂッツヅテデトドナニヌネノハバパヒビピフブプヘベペホボポマミムメモャヤュユョヨラリルレロワヲン０１２３４５６７８９ＡＢＣＤＥＦＧＨＩＪＫＬＭＮＯＰＱＲＳＴＵＶＷＸＹＺａｂｃｄｅｆｇｈｉｊｋｌｍｎｏｐｑｒｓｔｕｖｗｘｙｚ\uffff！？、。…・／「」『』（）♂♀＋ー×÷＝～：；．，♠♣♥♦★◎○□△◇＠♪％☀☁☂☃①②③④⑤⑥⑦円♈♉♊♋♌♍♎♏←↑↓→►＆0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyzÀÁÂÃÄÅÆÇÈÉÊËÌÍÎÏÐÑÒÓÔÕÖ⑧ØÙÚÛÜÝÞßàáâãäåæçèéêëìíîïðñòóôõö⑨øùúûüýþÿŒœŞşªº⑩⑪⑫$¡¿!?,.⑬･/‘'“”„«»()⑭⑮+-*#=&~:;⑯⑰⑱⑲⑳⑴⑵⑶⑷⑸@⑹%⑺⑻⑼⑽⑾⑿⒀⒁⒂⒃⒄ ⒅⒆⒇⒈⒉⒊⒋⒌⒍°_＿⒎⒏"
TABLE_KOR = '\uffff가각간갇갈갉갊감갑값갓갔강갖갗같갚갛개객갠갤갬갭갯갰갱갸갹갼걀걋걍걔걘걜거걱건걷걸걺검겁것겄겅겆겉겊겋게겐겔겜겝겟겠겡겨격겪견겯결겸겹겻겼경곁계곈곌곕곗고곡곤곧골곪곬곯곰곱곳공곶과곽관괄괆괌괍괏광괘괜괠괩괬괭괴괵괸괼굄굅굇굉교굔굘굡굣구국군굳굴굵굶굻굼굽굿궁궂궈궉권궐궜궝궤궷귀귁귄귈귐귑귓규균귤그극근귿글긁금급긋긍긔기긱긴긷길긺김깁깃깅깆깊까깍깎깐깔깖깜깝깟깠깡깥깨깩깬깰깸깹깻깼깽꺄꺅꺌꺼꺽꺾껀껄껌껍껏껐껑께껙껜껨껫껭껴껸껼꼇꼈꼍꼐꼬꼭꼰꼲꼴꼼꼽꼿꽁꽂꽃꽈꽉꽐꽜꽝꽤꽥꽹꾀꾄꾈꾐꾑꾕꾜꾸꾹꾼꿀꿇꿈꿉꿋꿍꿎꿔꿜꿨꿩꿰꿱꿴꿸뀀뀁뀄뀌뀐뀔뀜뀝뀨끄끅끈끊끌끎끓끔끕끗끙끝끼끽낀낄낌낍낏낑나낙낚난낟날낡낢남납낫났낭낮낯낱낳내낵낸낼냄냅냇냈냉냐냑냔냘냠냥너넉넋넌널넒넓넘넙넛넜넝넣네넥넨넬넴넵넷넸넹녀녁년녈념녑녔녕녘녜녠노녹논놀놂놈놉놋농높놓놔놘놜놨뇌뇐뇔뇜뇝뇟뇨뇩뇬뇰뇹뇻뇽누눅눈눋눌눔눕눗눙눠눴눼뉘뉜뉠뉨뉩뉴뉵뉼늄늅늉느늑는늘늙늚늠늡늣능늦늪늬늰늴니닉닌닐닒님닙닛닝닢다닥닦단닫달닭닮닯닳담답닷닸당닺닻닿대댁댄댈댐댑댓댔댕댜더덕덖던덛덜덞덟덤덥덧덩덫덮데덱덴델뎀뎁뎃뎄뎅뎌뎐뎔뎠뎡뎨뎬도독돈돋돌돎돐돔돕돗동돛돝돠돤돨돼됐되된될됨됩됫됴두둑둔둘둠둡둣둥둬뒀뒈뒝뒤뒨뒬뒵뒷뒹듀듄듈듐듕드득든듣들듦듬듭듯등듸디딕딘딛딜딤딥딧딨딩딪따딱딴딸땀땁땃땄땅땋때땍땐땔땜땝땟땠땡떠떡떤떨떪떫떰떱떳떴떵떻떼떽뗀뗄뗌뗍뗏뗐뗑뗘뗬또똑똔똘똥똬똴뙈뙤뙨뚜뚝뚠뚤뚫뚬뚱뛔뛰뛴뛸뜀뜁뜅뜨뜩뜬뜯뜰뜸뜹뜻띄띈띌띔띕띠띤띨띰띱띳띵라락란랄람랍랏랐랑랒랖랗래랙랜랠램랩랫랬랭랴략랸럇량러럭런럴럼럽럿렀렁렇레렉렌렐렘렙렛렝려력련렬렴렵렷렸령례롄롑롓로록론롤롬롭롯롱롸롼뢍뢨뢰뢴뢸룀룁룃룅료룐룔룝룟룡루룩룬룰룸룹룻룽뤄뤘뤠뤼뤽륀륄륌륏륑류륙륜률륨륩륫륭르륵른를름릅릇릉릊릍릎리릭린릴림립릿링마막만많맏말맑맒맘맙맛망맞맡맣매맥맨맬맴맵맷맸맹맺먀먁먈먕머먹먼멀멂멈멉멋멍멎멓메멕멘멜멤멥멧멨멩며멱면멸몃몄명몇몌모목몫몬몰몲몸몹못몽뫄뫈뫘뫙뫼묀묄묍묏묑묘묜묠묩묫무묵묶문묻물묽묾뭄뭅뭇뭉뭍뭏뭐뭔뭘뭡뭣뭬뮈뮌뮐뮤뮨뮬뮴뮷므믄믈믐믓미믹민믿밀밂밈밉밋밌밍및밑바박밖밗반받발밝밞밟밤밥밧방밭배백밴밸뱀뱁뱃뱄뱅뱉뱌뱍뱐뱝버벅번벋벌벎범법벗벙벚베벡벤벧벨벰벱벳벴벵벼벽변별볍볏볐병볕볘볜보복볶본볼봄봅봇봉봐봔봤봬뵀뵈뵉뵌뵐뵘뵙뵤뵨부북분붇불붉붊붐붑붓붕붙붚붜붤붰붸뷔뷕뷘뷜뷩뷰뷴뷸븀븃븅브븍븐블븜븝븟비빅빈빌빎빔빕빗빙빚빛빠빡빤빨빪빰빱빳빴빵빻빼빽뺀뺄뺌뺍뺏뺐뺑뺘뺙뺨뻐뻑뻔뻗뻘뻠뻣뻤뻥뻬뼁뼈뼉뼘뼙뼛뼜뼝뽀뽁뽄뽈뽐뽑뽕뾔뾰뿅뿌뿍뿐뿔뿜뿟뿡쀼쁑쁘쁜쁠쁨쁩삐삑삔삘삠삡삣삥사삭삯산삳살삵삶삼삽삿샀상샅새색샌샐샘샙샛샜생샤샥샨샬샴샵샷샹섀섄섈섐섕서석섞섟선섣설섦섧섬섭섯섰성섶세섹센셀셈셉셋셌셍셔셕션셜셤셥셧셨셩셰셴셸솅소속솎손솔솖솜솝솟송솥솨솩솬솰솽쇄쇈쇌쇔쇗쇘쇠쇤쇨쇰쇱쇳쇼쇽숀숄숌숍숏숑수숙순숟술숨숩숫숭숯숱숲숴쉈쉐쉑쉔쉘쉠쉥쉬쉭쉰쉴쉼쉽쉿슁슈슉슐슘슛슝스슥슨슬슭슴습슷승시식신싣실싫심십싯싱싶싸싹싻싼쌀쌈쌉쌌쌍쌓쌔쌕쌘쌜쌤쌥쌨쌩썅써썩썬썰썲썸썹썼썽쎄쎈쎌쏀쏘쏙쏜쏟쏠쏢쏨쏩쏭쏴쏵쏸쐈쐐쐤쐬쐰쐴쐼쐽쑈쑤쑥쑨쑬쑴쑵쑹쒀쒔쒜쒸쒼쓩쓰쓱쓴쓸쓺쓿씀씁씌씐씔씜씨씩씬씰씸씹씻씽아악안앉않알앍앎앓암압앗았앙앝앞애액앤앨앰앱앳앴앵야약얀얄얇얌얍얏양얕얗얘얜얠얩어억언얹얻얼얽얾엄업없엇었엉엊엌엎에엑엔엘엠엡엣엥여역엮연열엶엷염엽엾엿였영옅옆옇예옌옐옘옙옛옜오옥온올옭옮옰옳옴옵옷옹옻와왁완왈왐왑왓왔왕왜왝왠왬왯왱외왹왼욀욈욉욋욍요욕욘욜욤욥욧용우욱운울욹욺움웁웃웅워웍원월웜웝웠웡웨웩웬웰웸웹웽위윅윈윌윔윕윗윙유육윤율윰윱윳융윷으윽은을읊음읍읏응읒읓읔읕읖읗의읜읠읨읫이익인일읽읾잃임입잇있잉잊잎자작잔잖잗잘잚잠잡잣잤장잦재잭잰잴잼잽잿쟀쟁쟈쟉쟌쟎쟐쟘쟝쟤쟨쟬저적전절젊점접젓정젖제젝젠젤젬젭젯젱져젼졀졈졉졌졍졔조족존졸졺좀좁좃종좆좇좋좌좍좔좝좟좡좨좼좽죄죈죌죔죕죗죙죠죡죤죵주죽준줄줅줆줌줍줏중줘줬줴쥐쥑쥔쥘쥠쥡쥣쥬쥰쥴쥼즈즉즌즐즘즙즛증지직진짇질짊짐집짓징짖짙짚짜짝짠짢짤짧짬짭짯짰짱째짹짼쨀쨈쨉쨋쨌쨍쨔쨘쨩쩌쩍쩐쩔쩜쩝쩟쩠쩡쩨쩽쪄쪘쪼쪽쫀쫄쫌쫍쫏쫑쫓쫘쫙쫠쫬쫴쬈쬐쬔쬘쬠쬡쭁쭈쭉쭌쭐쭘쭙쭝쭤쭸쭹쮜쮸쯔쯤쯧쯩찌찍찐찔찜찝찡찢찧차착찬찮찰참찹찻찼창찾채책챈챌챔챕챗챘챙챠챤챦챨챰챵처척천철첨첩첫첬청체첵첸첼쳄쳅쳇쳉쳐쳔쳤쳬쳰촁초촉촌촐촘촙촛총촤촨촬촹최쵠쵤쵬쵭쵯쵱쵸춈추축춘출춤춥춧충춰췄췌췐취췬췰췸췹췻췽츄츈츌츔츙츠측츤츨츰츱츳층치칙친칟칠칡침칩칫칭카칵칸칼캄캅캇캉캐캑캔캘캠캡캣캤캥캬캭컁커컥컨컫컬컴컵컷컸컹케켁켄켈켐켑켓켕켜켠켤켬켭켯켰켱켸코콕콘콜콤콥콧콩콰콱콴콸쾀쾅쾌쾡쾨쾰쿄쿠쿡쿤쿨쿰쿱쿳쿵쿼퀀퀄퀑퀘퀭퀴퀵퀸퀼큄큅큇큉큐큔큘큠크큭큰클큼큽킁키킥킨킬킴킵킷킹타탁탄탈탉탐탑탓탔탕태택탠탤탬탭탯탰탱탸턍터턱턴털턺텀텁텃텄텅테텍텐텔템텝텟텡텨텬텼톄톈토톡톤톨톰톱톳통톺톼퇀퇘퇴퇸툇툉툐투툭툰툴툼툽툿퉁퉈퉜퉤튀튁튄튈튐튑튕튜튠튤튬튱트특튼튿틀틂틈틉틋틔틘틜틤틥티틱틴틸팀팁팃팅파팍팎판팔팖팜팝팟팠팡팥패팩팬팰팸팹팻팼팽퍄퍅퍼퍽펀펄펌펍펏펐펑페펙펜펠펨펩펫펭펴편펼폄폅폈평폐폘폡폣포폭폰폴폼폽폿퐁퐈퐝푀푄표푠푤푭푯푸푹푼푿풀풂품풉풋풍풔풩퓌퓐퓔퓜퓟퓨퓬퓰퓸퓻퓽프픈플픔픕픗피픽핀필핌핍핏핑하학한할핥함합핫항해핵핸핼햄햅햇했행햐향허헉헌헐헒험헙헛헝헤헥헨헬헴헵헷헹혀혁현혈혐협혓혔형혜혠혤혭호혹혼홀홅홈홉홋홍홑화확환활홧황홰홱홴횃횅회획횐횔횝횟횡효횬횰횹횻후훅훈훌훑훔훗훙훠훤훨훰훵훼훽휀휄휑휘휙휜휠휨휩휫휭휴휵휸휼흄흇흉흐흑흔흖흗흘흙흠흡흣흥흩희흰흴흼흽힁히힉힌힐힘힙힛힝\uffff\uffffㄱㄲㄴㄷㄸㄹㅁㅂㅃㅅㅆㅇㅈㅉㅊㅋㅌㅍㅎㅏㅐㅑㅒㅓㅔㅕㅖㅗㅛㅜㅠㅡㅣ\uffff\uffff\uffff\uffff\uffff\uffff\uffff\uffff\uffff\uffff\uffff\uffff\uffff\uffff\uffff뢔쌰쎼쓔쬬'
KOR_START = 0x400

GIFT_TYPES = {
    0: "None", 1: "Pokemon", 2: "PokemonEgg", 3: "Item", 4: "Rule",
    5: "Goods", 6: "HasSubType", 7: "ManaphyEgg", 8: "MemberCard",
    9: "OaksLetter", 10: "AzureFlute", 11: "PoketchApp", 12: "SecretKey",
    13: "PokemonMovie", 14: "PokewalkerCourse", 15: "MemorialPhoto",
}
BLOCK_POSITION = [
    0, 1, 2, 3, 0, 1, 3, 2, 0, 2, 1, 3, 0, 3, 1, 2,
    0, 2, 3, 1, 0, 3, 2, 1, 1, 0, 2, 3, 1, 0, 3, 2,
    2, 0, 1, 3, 2, 0, 3, 1, 3, 0, 1, 2, 3, 0, 2, 1,
    1, 2, 0, 3, 1, 3, 0, 2, 2, 1, 0, 3, 3, 1, 0, 2,
    2, 3, 0, 1, 2, 3, 1, 0, 3, 1, 2, 0, 2, 3, 1, 0,
    2, 1, 3, 0, 3, 1, 2, 0, 1, 3, 2, 1, 3, 0, 2, 1,
    0, 1, 2, 3, 0, 1, 3, 2, 0, 2, 1, 3, 0, 3, 1, 2,
    0, 2, 3, 1, 0, 3, 2, 1, 1, 0, 2, 3, 1, 0, 3, 2,
]
VERSION_NAMES = {0: "unspecified", 7: "HeartGold", 8: "SoulSilver", 10: "Diamond",
                 11: "Pearl", 12: "Platinum", 16: "BattleRevolution"}
LANGUAGE_NAMES = {0: "recipient", 1: "jpn", 2: "eng", 3: "fre", 4: "ita",
                  5: "ger", 7: "spa", 8: "kor"}
LANGUAGE_ORDER = ["eng", "jpn", "kor", "fre", "ger", "ita", "spa"]
RIBBON_BYTES = {
    0x24: ["champion_sinnoh", "ability", "ability_great", "ability_double",
           "ability_multi", "ability_pair", "ability_world", "alert"],
    0x25: ["shock", "downcast", "careless", "relax", "snooze", "smile",
           "gorgeous", "royal"],
    0x26: ["gorgeous_royal", "footprint", "record", "event", "legend",
           "champion_world", "birthday", "special"],
    0x27: ["souvenir", "wishing", "classic", "premier"],
    0x60: ["g4_cool", "g4_cool_great", "g4_cool_ultra", "g4_cool_master",
           "g4_beauty", "g4_beauty_great", "g4_beauty_ultra", "g4_beauty_master"],
    0x61: ["g4_cute", "g4_cute_great", "g4_cute_ultra", "g4_cute_master",
           "g4_smart", "g4_smart_great", "g4_smart_ultra", "g4_smart_master"],
    0x62: ["g4_tough", "g4_tough_great", "g4_tough_ultra", "g4_tough_master"],
}
HGSS_COMPAT_BITS = 0x0180


def u16(data, off):
    return struct.unpack_from("<H", data, off)[0]


def u32(data, off):
    return struct.unpack_from("<I", data, off)[0]


def i32(data, off):
    return struct.unpack_from("<i", data, off)[0]


def crypt_array(data, seed):
    out = bytearray(data)
    for i in range(0, len(out), 2):
        seed = (0x41C64E6D * seed + 0x6073) & 0xFFFFFFFF
        val = u16(out, i) ^ (seed >> 16)
        struct.pack_into("<H", out, i, val)
    return bytes(out)


def shuffle45(data, sv):
    # data: the 128 shuffle bytes (stored offsets 8..136); blocks of 32.
    if sv == 0:
        return data
    blocks = [data[i:i + 32] for i in range(0, 128, 32)]
    perm = [0, 1, 2, 3]
    slot_of = [0, 1, 2, 3]
    wanted = BLOCK_POSITION[sv * 4:sv * 4 + 4]
    for i in range(3):
        desired = wanted[i]
        j = slot_of[desired]
        if j == i:
            continue
        blocks[i], blocks[j] = blocks[j], blocks[i]
        block_at_i = perm[i]
        perm[j] = block_at_i
        slot_of[block_at_i] = j
    return b"".join(blocks)


def decrypt45(pk):
    # PokeCrypto.Decrypt45 over a 236-byte party-sized template.
    pv = u32(pk, 0)
    chk = u16(pk, 6)
    sv = (pv >> 13) & 31
    shuffle = crypt_array(pk[8:136], chk)
    shuffle = shuffle45(shuffle, sv)
    rest = crypt_array(pk[136:], pv) if len(pk) > 136 else b""
    return pk[:8] + shuffle + rest


def checksum_ok(pk):
    total = 0
    for i in range(8, 136, 2):
        total = (total + u16(pk, i)) & 0xFFFF
    return total == u16(pk, 6)


def decode_pk(raw236):
    """Return (pk_bytes, encoding) where encoding is 'decoded' (WC4) or 'encrypted' (PCD)."""
    if checksum_ok(raw236):
        return raw236, "decoded"
    decrypted = decrypt45(raw236)
    if checksum_ok(decrypted):
        return decrypted, "encrypted"
    raise ValueError("stored checksum verifies in neither decoded nor decrypted form")


def decode_text(data):
    chars = []
    for i in range(0, len(data) - 1, 2):
        val = u16(data, i)
        if val in (0, 0xFFFF):
            break
        if val < len(TABLE_INT):
            chars.append(TABLE_INT[val])
        elif KOR_START <= val < KOR_START + len(TABLE_KOR):
            chars.append(TABLE_KOR[val - KOR_START])
        else:
            chars.append("\ufffd")
    text = "".join(chars).replace("\u246d", "\u2642").replace("\u246e", "\u2640")
    return text


def slugify(text):
    slug = re.sub(r"[^a-z0-9]+", "-", text.lower()).strip("-")
    return slug


def parse_filename(name):
    m = re.match(r"^(?:(\d{3})|---)\s+(.+?)\s+-\s+(.*?)\s*\((ENG|JPN|KOR|FRE|GER|ITA|SPA)\)(?:\s*\((P|C)\))?\.wc4$", name)
    if not m:
        return None
    card_token, mask, campaign, lang_suffix, marker = m.groups()
    return {"card_token": card_token, "filename_mask": mask.strip(),
            "campaign": campaign.strip(), "language_suffix": lang_suffix,
            "marker": marker}


def campaign_slug(campaign):
    return slugify(campaign)


def shiny_checksum(pid, tid, sid):
    # Gen IV shininess compares the full 16-bit XOR of the trainer
    # ids and both PID halves: shiny exactly when the XOR is
    # below 8. Masking the shifted halves to five bits would
    # accept false shinies (the 2009 birthday Charmander vector
    # has full XOR 7427 and is not shiny).
    return (tid ^ sid ^ (pid >> 16) ^ (pid & 0xFFFF)) < 8


def ability_policy(pk, gift_type, pid):
    # The source byte is the raw ability id, and it is
    # authoritative for ordinary historical mon conversion: the
    # HGSS conversion selects a PID and recalculates gender
    # without re-deriving the ability (SetMonPersonality, not
    # UpdateMonAbility), and the PKHeX PGT conversion retains
    # the forced ability when generating a new PID. The mode is
    # derived slot metadata only: a fixed PID fixes which slot
    # the raw id occupies, a generated PID leaves the nominal
    # permission to the generated parity, and the Manaphy egg
    # may take either slot. A generator must not override the
    # raw ability_id from the mode.
    if gift_type == 7:
        mode = "any_12"
    elif pid > 1:
        mode = "only_second" if pid & 1 else "only_first"
    else:
        mode = "pid_low_bit"
    return {"mode": mode, "ability_id": pk[0x15]}


def pokemon_template(pk, gift_type):
    pid = u32(pk, 0)
    species = u16(pk, 8)
    iv32 = u32(pk, 0x38)
    tid = u16(pk, 0x0C)
    sid = u16(pk, 0x0E)
    ot = decode_text(pk[0x68:0x78])
    nickname = decode_text(pk[0x48:0x5A])
    is_manaphy_egg = gift_type == 7
    if is_manaphy_egg:
        species = 490
    if pid > 1:
        pid_policy = {"mode": "fixed", "value": pid}
    elif pid == 1:
        pid_policy = {"mode": "random_anti_shiny"}
    else:
        pid_policy = {"mode": "random"}
    if is_manaphy_egg or (iv32 >> 30) & 1:
        shiny_policy = {"mode": "random"}
    elif pid == 1:
        shiny_policy = {"mode": "never"}
    elif pid > 1 and shiny_checksum(pid, tid, sid):
        shiny_policy = {"mode": "always"}
    else:
        shiny_policy = {"mode": "never"}
    fixed_ivs = iv32 & 0x3FFFFFFF
    if fixed_ivs:
        iv_policy = {"mode": "fixed", "hp": fixed_ivs & 31, "attack": (fixed_ivs >> 5) & 31,
                     "defense": (fixed_ivs >> 10) & 31, "speed": (fixed_ivs >> 15) & 31,
                     "special_attack": (fixed_ivs >> 20) & 31, "special_defense": (fixed_ivs >> 25) & 31}
    else:
        iv_policy = {"mode": "random"}
    ball_dp = pk[0x83]
    ball_hgss = pk[0x86]
    egg_location = u16(pk, 0x7E)
    is_egg_type = gift_type in (2, 7)
    ribbons = []
    for off, names in RIBBON_BYTES.items():
        byte = pk[off]
        for bit, rname in enumerate(names):
            if byte & (1 << bit):
                ribbons.append(rname)
    moves = []
    for idx in range(4):
        mid = u16(pk, 0x28 + 2 * idx)
        if mid:
            moves.append({"move_id": mid, "pp": pk[0x30 + idx], "pp_ups": pk[0x34 + idx]})
    if ot:
        ot_policy = {"mode": "fixed", "trainer_id": tid, "secret_id": sid,
                     "original_trainer": ot, "original_trainer_gender": pk[0x84] >> 7}
    else:
        ot_policy = {"mode": "recipient"}
    if pid > 1:
        nature_policy = {"mode": "fixed", "value": pid % 25}
    elif pid == 1:
        nature_policy = {"mode": "random_anti_shiny"}
    else:
        nature_policy = {"mode": "random"}
    is_egg = is_egg_type or bool((iv32 >> 30) & 1)
    level = 1 if is_manaphy_egg else (pk[0x84] & 0x7F)
    return {
        "species_id": species,
        "form": pk[0x40] >> 3,
        "is_egg": is_egg,
        "fateful_encounter": bool(pk[0x40] & 1) or is_manaphy_egg,
        "gender_policy": {"mode": "fixed", "value": (pk[0x40] >> 1) & 3},
        "ability_policy": ability_policy(pk, gift_type, pid),
        "nature_policy": nature_policy,
        "pid_policy": pid_policy,
        "shiny_policy": shiny_policy,
        "iv_policy": iv_policy,
        "original_trainer_policy": ot_policy,
        "language_policy": {"mode": "fixed", "value": LANGUAGE_NAMES.get(pk[0x17], str(pk[0x17]))},
        "nickname_policy": {"mode": "template", "value": nickname,
                            "is_nicknamed": bool((iv32 >> 31) & 1)},
        "friendship": pk[0x14],
        "held_item_id": u16(pk, 0x0A),
        "ball_id": max(ball_dp, ball_hgss),
        "ball_dppt": ball_dp,
        "ball_hgss": ball_hgss,
        "met_level": pk[0x84] & 0x7F,
        "level": level,
        "origin_version_id": pk[0x5F],
        "origin_version": VERSION_NAMES.get(pk[0x5F], str(pk[0x5F])),
        "egg_location_source": egg_location,
        "met_location_source": u16(pk, 0x80),
        "met_location_effective": None if is_egg_type else egg_location + 3000,
        "egg_location_effective": egg_location + 3000 if is_egg_type else None,
        "contest": {"cool": pk[0x1E], "beauty": pk[0x1F], "cute": pk[0x20],
                    "smart": pk[0x21], "tough": pk[0x22], "sheen": pk[0x23]},
        "evs": {"hp": pk[0x18], "attack": pk[0x19], "defense": pk[0x1A],
                "speed": pk[0x1B], "special_attack": pk[0x1C], "special_defense": pk[0x1D]},
        "moves": moves,
        "ribbons": ribbons,
    }


def semantic_core(decoded, template):
    if template is not None:
        pid = template["pid_policy"]
        core = ["pokemon", template["species_id"], template["form"], template["is_egg"],
                pid.get("value", pid["mode"]), json.dumps(template["iv_policy"], sort_keys=True),
                template["held_item_id"], template["ball_id"], template["met_level"],
                template["egg_location_source"], template["met_location_source"],
                template["friendship"], template["fateful_encounter"],
                template["gender_policy"]["value"], json.dumps(template["ability_policy"], sort_keys=True),
                tuple((m["move_id"], m["pp"], m["pp_ups"]) for m in template["moves"]),
                tuple(template["ribbons"])]
        return tuple(core)
    return ("other", decoded["gift_type"], decoded["item_id"], decoded["item_sub_id"])


def kind_for(gift_type):
    if gift_type in (1, 13):
        return "pokemon"
    if gift_type in (2, 7):
        return "egg"
    if gift_type == 14:
        return "pokewalker_course"
    return "item"


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--archive", required=True, help="pinned EventsGallery tarball")
    parser.add_argument("--out", required=True, help="output catalog directory")
    parser.add_argument("--archive-sha256", default="", help="expected tarball SHA-256 (verified when given)")
    parser.add_argument("--supplement", default=str(Path(__file__).resolve().with_name("gift_supplement.json")),
                        help="curated supplemental gift records merged into the catalog (default: gift_supplement.json beside this script; empty string disables)")
    args = parser.parse_args()

    # Curated supplements are first-class source input for
    # distributions with no archived card (e.g. the Ranger
    # Manaphy Egg). They are merged deterministically below so a
    # rebuild can never silently drop a scheduled gift.
    supplement = {"gifts": [], "sources": []}
    if args.supplement:
        supplement_path = Path(args.supplement)
        if not supplement_path.is_file():
            print(f"supplement file missing: {supplement_path}", file=sys.stderr)
            return 1
        supplement = json.loads(supplement_path.read_text(encoding="utf-8"))

    archive_bytes = Path(args.archive).read_bytes()
    archive_sha = hashlib.sha256(archive_bytes).hexdigest()
    if args.archive_sha256 and args.archive_sha256 != archive_sha:
        print(f"archive SHA-256 mismatch: {archive_sha}", file=sys.stderr)
        return 1

    prefix = None
    entries = []
    with tarfile.open(args.archive, "r:*") as tf:
        members = [m for m in tf.getmembers() if "/Released/Gen 4/Wondercards/" in m.name]
        for m in members:
            marker = "/Released/Gen 4/Wondercards/"
            rel = m.name.split(marker, 1)[1]
            if prefix is None:
                prefix = m.name.split(marker, 1)[0]
            if m.isdir():
                entries.append({"path": "Released/Gen 4/Wondercards/" + rel,
                                "sha256": None, "size_bytes": 0,
                                "disposition": "directory",
                                "provenance": "archive directory entry",
                                "rights": "no content",
                                "source_language": rel.split("/")[0].lower()
                                if re.fullmatch(r"(ENG|JPN|KOR|FRE|GER|ITA|SPA)", rel.split("/")[0]) else None,
                                "decoded_card_id": None, "template_game_mask": None,
                                "gift_kind": None, "gift_type_detail": None,
                                "stable_gift_id": None, "variant_group": None,
                                "variant_id": None, "eligible": False,
                                "exclusion_reason": "directory"})
                continue
            raw = tf.extractfile(m).read()
            rel_path = "Released/Gen 4/Wondercards/" + rel
            digest = hashlib.sha256(raw).hexdigest()
            if len(raw) != 856:
                raise ValueError(f"{rel_path}: unexpected size {len(raw)}")
            gift_type = u16(raw, 0)
            compat = u16(raw, 0x14C)
            card_id = u16(raw, 0x150)
            language_dir = rel.split("/")[0].lower()
            parsed = parse_filename(Path(rel).name)
            campaign = parsed["campaign"] if parsed else Path(rel).name
            campaign_slug_value = campaign_slug(campaign)
            raw236 = raw[8:8 + 236]
            encoding = "decoded"
            template = None
            pk = None
            if gift_type in (1, 2, 7, 13):
                pk, encoding = decode_pk(raw236)
                template = pokemon_template(pk, gift_type)
            decoded = {"gift_type": gift_type, "item_id": i32(raw, 4), "item_sub_id": i32(raw, 8)}
            entries.append({
                "path": rel_path, "sha256": digest, "size_bytes": len(raw),
                "source_language": language_dir, "decoded_card_id": card_id,
                "template_game_mask": compat, "gift_kind": kind_for(gift_type),
                "gift_type_detail": GIFT_TYPES.get(gift_type, str(gift_type)),
                "encoding": encoding,
                "_campaign": campaign, "_campaign_slug": campaign_slug_value,
                "_parsed": parsed, "_template": template, "_decoded": decoded,
                "_rel": rel,
            })

    # Classification and grouping.
    def classify(e):
        name = Path(e["_rel"]).name
        low = name.lower()
        campaign_low = e["_campaign"].lower()
        gift_type = e["_decoded"]["gift_type"]
        compat = e["template_game_mask"]
        if "simulated" in low:
            return "excluded-simulated", "filename marks a simulated (non-released) record"
        if gift_type == 3 and e["_decoded"]["item_id"] == 533:
            return "excluded-unreleased", "Lock Capsule was never released"
        if gift_type in (1, 13) and e["_template"] is not None and e["_template"]["species_id"] == 0:
            return "excluded-partial", "pokemon record carries no species template"
        if "battle revolution items" in e["_rel"].lower():
            return "eligible-companion", "Battle Revolution item reward"
        if any(s in campaign_low for s in ("almia", "kyle riolu", "oblivia", "ranger", "boyfriend", "poketopia", "pokétopia")):
            return "eligible-companion", "companion-game distribution"
        if gift_type == 7:
            return "eligible-companion", "Manaphy egg distribution"
        if "pikachu-colored pichu" in campaign_low and e["_template"] and e["_template"]["species_id"] == 172:
            return "eligible-adapter", "Pichu event originally distributed outside HGSS compatibility"
        if "movie arceus" in campaign_low and e["_template"] and e["_template"]["species_id"] == 493:
            return "eligible-adapter", "Arceus event originally distributed outside HGSS compatibility"
        if compat & HGSS_COMPAT_BITS:
            return "eligible-hgss", "decoded compatibility mask includes HGSS"
        return "excluded-not-hgss-compatible", "decoded compatibility mask excludes HGSS and no adapter rule applies"

    eligible = []
    for e in entries:
        if e.get("disposition") == "directory":
            continue
        disposition, reason = classify(e)
        e["disposition"] = disposition
        e["exclusion_reason"] = None if disposition.startswith("eligible") else reason
        e["eligible"] = disposition.startswith("eligible")
        if e["_parsed"] and e["_parsed"]["marker"] == "P":
            e["provenance"] = "PGT-derived placeholder wondercard (partial record); decoded template only"
        elif e["encoding"] == "encrypted":
            e["provenance"] = "PCD with encrypted template, decoded once"
        else:
            e["provenance"] = "converted WC4 with decoded template"
        e["rights"] = "factual generation fields only; raw blob and card presentation text not redistributed"
        if e["eligible"]:
            eligible.append(e)

    groups = {}
    for e in eligible:
        key = (e["_campaign"].lower(), semantic_core(e["_decoded"], e["_template"]))
        groups.setdefault(key, []).append(e)

    gifts = []
    used_ids = set()
    for key in sorted(groups.keys(), key=lambda k: json.dumps(k, default=str)):
        members = sorted(groups[key], key=lambda x: x["path"])
        first = members[0]
        kind = first["gift_kind"]
        base_slug = first["_campaign_slug"] or f"card-{first['_parsed']['card_token'] if first['_parsed'] else 'unknown'}"
        if kind == "pokemon" and first["_template"]:
            suggested = f"{base_slug}-{first['_template']['species_id']}" if base_slug else f"species-{first['_template']['species_id']}"
        elif kind == "egg":
            suggested = f"{base_slug}-egg"
        elif kind == "item":
            suggested = f"{base_slug}-{first['_decoded']['item_id']}"
        elif kind == "pokewalker_course":
            suggested = f"{base_slug}-course"
        else:
            suggested = base_slug
        suggested = slugify(suggested) or "gift"
        gift_id = suggested
        counter = 2
        while gift_id in used_ids:
            gift_id = f"{suggested}-{counter}"
            counter += 1
        used_ids.add(gift_id)

        by_language = {}
        for member in members:
            by_language.setdefault(member["source_language"], []).append(member)
        variants = []
        for language in LANGUAGE_ORDER:
            if language not in by_language:
                continue
            chosen = sorted(by_language[language], key=lambda x: x["path"])[0]
            for dup in by_language[language]:
                if dup is not chosen:
                    dup["disposition"] = "duplicate-variant-merged"
                    dup["exclusion_reason"] = "same-language variant superseded by the canonical variant"
                    dup["stable_gift_id"] = gift_id
                    dup["variant_group"] = gift_id
                    dup["variant_id"] = language
            variant = {
                "variant_id": language,
                "language": language,
                "source_card_id": chosen["decoded_card_id"],
                "original_card_id": chosen["decoded_card_id"],
                "compatibility": chosen["template_game_mask"],
                "filename_game_mask": chosen["_parsed"]["filename_mask"] if chosen["_parsed"] else None,
                "template_game_family": "hgss",
                "source_region": chosen["source_language"],
                "provenance": chosen["provenance"],
                "gift_type_detail": chosen["gift_type_detail"],
            }
            if chosen["_template"] is not None:
                variant["template"] = chosen["_template"]
            else:
                if kind == "pokewalker_course":
                    variant["template"] = {"pokewalker_course_id": chosen["_decoded"]["item_id"] & 0xFF}
                else:
                    variant["template"] = {"item_id": chosen["_decoded"]["item_id"],
                                           "item_sub_id": chosen["_decoded"]["item_sub_id"]}
            canonical = json.dumps(variant["template"], sort_keys=True, separators=(",", ":"), ensure_ascii=False)
            variant["template_sha256"] = hashlib.sha256(canonical.encode("utf-8")).hexdigest()
            variants.append(variant)
            chosen["stable_gift_id"] = gift_id
            chosen["variant_group"] = gift_id
            chosen["variant_id"] = language
            chosen["disposition"] = "scheduled-variant"
        canonical_variant = "eng" if any(v["variant_id"] == "eng" for v in variants) else variants[0]["variant_id"]
        gifts.append({
            "gift_id": gift_id, "kind": kind,
            "gift_type_detail": first["gift_type_detail"],
            "campaign": first["_campaign"],
            "canonical_variant_id": canonical_variant,
            "variants": variants,
            "_disposition": first["disposition"], "_template": first["_template"],
            "_decoded": first["_decoded"],
        })

    gifts.sort(key=lambda g: g["gift_id"])

    # Merge curated supplemental records: same gift shape as
    # generated records, template digests recomputed (and
    # checked when the supplement carries one), IDs must not
    # collide with archived gifts.
    generated_ids = {g["gift_id"] for g in gifts}
    for supp in supplement.get("gifts", []):
        if supp["gift_id"] in generated_ids:
            print(f"supplement gift_id collides with archived gift: {supp['gift_id']}", file=sys.stderr)
            return 1
        for variant in supp.get("variants", []):
            if "template" in variant:
                canonical = json.dumps(variant["template"], sort_keys=True, separators=(",", ":"), ensure_ascii=False)
                digest = hashlib.sha256(canonical.encode("utf-8")).hexdigest()
                if variant.get("template_sha256", digest) != digest:
                    print(f"supplement template_sha256 mismatch for {supp['gift_id']}", file=sys.stderr)
                    return 1
                variant["template_sha256"] = digest
        first_variant = supp["variants"][0] if supp.get("variants") else {}
        supp["_template"] = first_variant.get("template")
        supp["_decoded"] = {"gift_type": 7 if supp.get("gift_type_detail") == "ManaphyEgg" else 0,
                             "item_id": 0, "item_sub_id": 0}
        supp["_disposition"] = "supplemental"
        gifts.append(supp)
        generated_ids.add(supp["gift_id"])
    gifts.sort(key=lambda g: g["gift_id"])
    for source in supplement.get("sources", []):
        if source.get("gift_id") not in generated_ids:
            print(f"supplement source names unknown gift: {source.get('gift_id')}", file=sys.stderr)
            return 1

    def priority(g):
        template = g["_template"]
        campaign_low = g["campaign"].lower()
        if template is not None and template["species_id"] == 172 and "pikachu-colored" in campaign_low:
            return 0
        if template is not None and template["species_id"] == 493 and "arceus" in campaign_low:
            return 0
        if g["kind"] == "item" and g["_decoded"]["item_id"] == 536:
            return 0
        if g["gift_type_detail"] in ("MemberCard", "OaksLetter", "SecretKey", "PoketchApp"):
            return 1
        return 2

    ordered = sorted(gifts, key=lambda g: (priority(g), g["gift_id"]))
    rotation_ids = [g["gift_id"] for g in ordered]

    for e in entries:
        for internal in ("_campaign", "_campaign_slug", "_parsed", "_template", "_decoded", "_rel"):
            e.pop(internal, None)
    for g in gifts:
        for internal in ("_disposition", "_template", "_decoded"):
            g.pop(internal, None)
    # Manifest provenance/evidence wording without card text.
    manifest = {
        "source_archive": "projectpokemon/EventsGallery",
        "source_commit": "f1f3095183ee54dca63216164adb1f278714ec55",
        "archive_tarball_sha256": archive_sha,
        "decoder": "scripts/extract_gift_catalog.py (offline Python decoder implementing pinned PKHeX PCD/PGT semantics)",
        "pkhex_commit": "cd20cbed02fb817663cd52ee711418a5d4563a4c",
        "rights_disposition": (
            "No LICENSE file exists at the pinned EventsGallery root, so no lawful basis to "
            "redistribute raw WC4/PCD blobs or card presentation text was found. This catalog "
            "commits only normalized factual generation fields decoded from each source file, "
            "with per-path SHA-256 provenance and classification in this manifest."
        ),
        "candidate_path_count": len(entries),
        "file_candidate_count": sum(1 for e in entries if e["disposition"] != "directory"),
        "supplemental_gift_count": len(supplement.get("gifts", [])),
        "supplemental_sources": supplement.get("sources", []),
        "entries": entries,
    }
    rotation = {
        "epoch": "2026-01-05T00:00:00Z",
        "revisions": [{"effective_week": 0, "ordered_gift_ids": rotation_ids}],
    }
    templates = {"gift_schema": "gen4-gift-v1", "gifts": gifts}

    out = Path(args.out)
    # The schedule is editable operational state, not extraction
    # output: an existing rotation.json in the output directory
    # is preserved verbatim (its revisions may already have
    # taken effect) after validating every scheduled ID against
    # the generated gift set. Rebuilding templates/manifest
    # never rewrites effective schedule history.
    existing_rotation = out / "rotation.json"
    if existing_rotation.is_file():
        preserved = json.loads(existing_rotation.read_text(encoding="utf-8"))
        for revision in preserved.get("revisions", []):
            for gift_id in revision.get("ordered_gift_ids", []):
                if gift_id not in generated_ids:
                    print(f"preserved rotation schedules unknown gift: {gift_id}", file=sys.stderr)
                    return 1
        rotation = preserved
    out.mkdir(parents=True, exist_ok=True)
    for name, payload in (("manifest.json", manifest), ("rotation.json", rotation), ("templates.json", templates)):
        text = json.dumps(payload, indent=1, sort_keys=True, ensure_ascii=False) + "\n"
        (out / name).write_text(text, encoding="utf-8")
    print(f"classified {len(entries)} paths ({manifest['file_candidate_count']} files); scheduled {len(rotation_ids)} gifts")
    return 0


if __name__ == "__main__":
    sys.exit(main())
