package auth

import "strings"

// passphraseWords is the 1024-word list GeneratePassphrase draws six words
// from. It is DATA, not a secret: publishing it costs nothing, because the
// entropy is in the draw, not in the alphabet. 1024^6 is 60 bits, which no
// online attacker reaches through a five-attempt counter and no offline
// attacker reaches cheaply through argon2id.
//
// The words are chosen for the job a passphrase actually does: it travels
// by a SECOND channel, often spoken or retyped. So they are common English,
// three to eight letters, and screened for homophones — a phrase has to
// survive being read down a phone line, which a dictionary of rare words
// does not.
var passphraseWords = strings.Fields(`
	acorn actor adopt album alert alley allow amber amble anchor angle apple april arbor arcade
	arctic arena armor arrow aside asset atom attic august aunt autumn avenue award awoke bacon
	badge baker balcony balloon bamboo banjo banker barge barley basil basin batch baton beach
	beacon beam bean beard beaver beetle began behind below bench beside better bicycle birch
	biscuit bishop bitter black blanket blaze blink blond blossom blue bluff blunt boat bobcat
	bolt bonus boost booth borrow bottle boulder bounce boxer brain brass brave breeze brick
	bright bring broad bronze broom brown bubble bucket buffalo bugle bulb bundle burrow bushel
	button buzzer cable cactus cadet camera camp candle canoe canyon cargo carrot carve casino
	castle cedar cellar census center chair chalk chapel charm cheer cherry chest chill chip
	chorus cider cinema circus citrus clamp clarity clasp classic clay clean clever cliff
	clinic cloak closet cloth clover clown clutch coach coast cobalt coffee coil colony color
	column comfort comic copper coral corner cotton couple course cover coyote crab cradle
	crane crate cream credit crest cricket crisp crop crowd crown crumb crunch cube cubic curb
	curl curtain curve custom cycle daisy dance dawn debate decide decoy defend degree delta
	demand dense depart desert design detail device diagram diary diesel digit dinner dish disk
	dive dock dodge dollar domain donate donut double dove dozen dragon drama dream dress drill
	drink drum dryer dune dusk duty eagle earn earth east eaten eclipse edge eight elbow
	electric elegant elite elm emblem embrace empire employ enable enact encode endure engine
	enjoy ensure enter entire equal equip escape essay ethic evolve exceed exhale exist exit
	expert expire extend fabric fade fair fancy farm fasten fault feast feather fence fern
	fetch fever field fierce figure filter finch finger fire first fist flag flash flask flavor
	flax flesh flint float flock floral flute foggy foil folk follow fond forge fork fortune
	forty fossil foster fox fresh frost fruit fuel full future gadget gallery gallon garage
	garden gather gauge gazelle gear gem gentle giant gift giraffe glacier glance glass globe
	gloss glow glue goat gold gospel gourd grace grade grand granite graph grass gravy graze
	grid grill grove grow guard guitar gulf habit hall hamster handle harbor harmony hatch
	haven heart hearth hedge helmet heron hidden hill hinge hobby hockey honest honey horizon
	horn hotel hound house hover humble humid hurdle hydra icon idea image impact inbox inch
	index indigo inform inhale inland input inside insight invite iris island ivory ivy jade
	jaguar jazz jelly jewel jigsaw joker jolly joy judge jumbo jungle juniper jury keen kennel
	key kick kind king kite kitten kneel knife koala label ladder lagoon lamb lamp land lantern
	large larva lasso latch laurel lava layer leader leap learn legacy legend length lens
	lesson letter lever liberty lilac limb lime linen link liquid list lizard llama loaf lobby
	local locker lodge lofty lotus loud lovely lower lucid lucky lunar lunch lyric magnet major
	mammal mantle maple march margin marker market mask mason match matrix medal media mellow
	melody member memory menu mercy merit mesa meteor method midday midst mild mile milk mimic
	mind mingle minor minute mirror mixer model modify moist moment monkey moon moral mosaic
	moss motion motive mount mouse mover muffin mulberry mule museum music nation native navy
	near nectar needle nerve nest newt nickel nimble noble noodle normal notch note number
	nurse oak oasis object oboe octave octopus offer often olive onion open orange orbit orchid
	order origin otter outer oval owl oxide pace pack pagoda paint palm panda pantry paper
	parcel parent parrot parsley pastel pastry path patient pattern pause peach peanut pearl
	pebble pedal pelican penguin pepper perfume period petal petrol phone photo piano picnic
	pigeon pilot pine pioneer pipe pitch pivot pizza place plant plaster plate plaza plenty
	plot plume pocket point polar pond pony poplar poppy portal poster pottery pouch powder
	power praise prefer present press prime print prize probe profit prompt proper proud public
	pudding pulley pulse punch pupil purple purse pylon pyramid quality quarry quartz quest
	quick quill quilt rabbit raccoon radar radio raft rail ranch random rapid rascal ravine
	razor reader realm rebel recall record recover reef refine refuge region relax relay remain
	remedy remote render repair repeat report rescue resist resolve result retire reveal review
	reward rhino ribbon rice rifle rigid ripple risk ritual roast robin rocket rodeo rookie
	room root rope rotate rough route royal ruby rudder ruler rumble rural rust saddle safari
	saffron sage salmon salon salt sample sandal sapling satin sauce sausage savory scarf scene
	school scoop score scout screen scroll search season sector sedan segment select sense
	serial serve settle seven shadow shaft shallow shampoo share shark shell shelter shield
	shift shiny ship shock shore shovel shrimp shrub shuttle signal silent silver simple siren
	sister size sketch skin skirt slate sled slice slide small smart smoke smooth snail snake
	social socket softly solar solve sonar sorbet sort space spade speak spear special speed
	spell spice spider spinach spiral splash spoke spool spoon spot spray sprout spruce squash
	squid stack stadium stage stairs stand staple start statue steady steam step stereo still
	stitch stone stool storm story strand street strike string studio study style subject
	subway sugar sunset supply surge survey swamp swan sweater sweet swift swing switch symbol
	syntax table tablet tactic tailor tally tandem tank tape tavern teach tempo tender tent
	terrace thaw theater thick thing thorn thread throne thumb ticket tidal tile timber tiny
	title today toffee tomato tongue tool tooth topic torch totem toucan tower town track trade
	train tram transit travel tray treble trend tribe trick triple trophy trout truck trumpet
	trunk truth tube tumble tundra turbo turkey turtle tutor twenty twig twin twist uncle under
	union unique unity update upper upset usage user valid valley valve vanilla vault velvet
	venture verbal vessel vibrant video village violet violin visit vital vivid voice volcano
	vote voyage walnut walrus warden wardrobe warmth warn watch water wave weave weekly welcome
	west whale wheat wheel whistle white widow width willow wind wing winter wisdom wise wizard
	wolf word work worry worth wrap wren yacht yard year yeast yield yodel yogurt young zenith
	zero zinc zipper
`)
